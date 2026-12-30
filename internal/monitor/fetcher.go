package monitor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sitne/scrim-tracker/internal/riot"
	"github.com/sitne/scrim-tracker/internal/store"
)

const (
	coachForbiddenMessage = "コーチ/観戦スロットでは試合詳細を取得できません（プレイヤースロットで参加してください）"
	hiddenHistoryMessage  = "履歴を隠す設定のカスタム、またはサーバー処理遅延のため取得できませんでした"
	// cancelledDuringFetchMessage はアプリ終了等によるキャンセル中断時の失敗理由です。
	// StatusFailed で台帳に残るため、次回起動後の「直近のカスタムを取り込む」で回収できます。
	cancelledDuringFetchMessage = "取得中にアプリが終了されたため中断しました（次回起動後に「直近のカスタムを取り込む」で再取得できます）"
)

// tryBeginFetch は fetching への登録を試みます。二重起動防止用です。
func (m *Monitor) tryBeginFetch(matchID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fetching == nil {
		m.fetching = make(map[string]bool)
	}
	if m.fetching[matchID] {
		return false
	}
	m.fetching[matchID] = true
	m.updatedAt = time.Now()
	return true
}

func (m *Monitor) endFetch(matchID string) {
	m.mu.Lock()
	if m.fetching != nil {
		delete(m.fetching, matchID)
	}
	m.updatedAt = time.Now()
	snap := m.snapshotLocked()
	m.mu.Unlock()
	m.callStatusChange(snap)
}

func (m *Monitor) saveFailedRecord(matchID string, lastErr string) {
	if m.st == nil {
		return
	}
	rec, ok := m.st.GetRecord(matchID)
	if !ok {
		rec = store.MatchRecord{MatchID: matchID, CapturedAt: time.Now().UTC()}
	}
	rec.Status = store.StatusFailed
	rec.LastError = lastErr
	rec.UpdatedAt = time.Now().UTC()
	if err := m.st.UpsertRecord(rec); err != nil {
		m.logf("monitor: saveFailedRecord upsert failed match=%s err=%v (original: %s)", matchID, err, lastErr)
	}
}

// saveCancelledRecord は ctx キャンセル中断時に、未保存の試合を
// StatusFailed としてベストエフォートで台帳へ記録します。
// 既に台帳に保存済み（HasMatch == true）の場合は上書きしません。
func (m *Monitor) saveCancelledRecord(matchID string) {
	if m.st == nil || m.st.HasMatch(matchID) {
		return
	}
	m.saveFailedRecord(matchID, cancelledDuringFetchMessage)
}

// syncDelays は SyncRecentCustomMatches 専用の極短リトライ遅延です。
// 履歴（match-history）に載っている過去試合は集計済みのため、
// 試合直後の段階待機（初回 5 秒等）を挟まず即時取得します。
// ただしテスト等で FetchDelays が極短に設定されている場合はそちらに従います。
func (m *Monitor) syncDelays() []time.Duration {
	if len(m.fetchDelays) > 0 {
		short := true
		for _, d := range m.fetchDelays {
			if d > 100*time.Millisecond {
				short = false
				break
			}
		}
		if short {
			return append([]time.Duration(nil), m.fetchDelays...)
		}
	}
	return []time.Duration{0, 2 * time.Second}
}

// FetchAndStoreMatch は matchID の試合詳細を取得してローカル保存し、
// 必要に応じてアップロードキューへ投入します。
// 試合直後の段階待機（[5s, 10s, ...]）を使う経路です。
func (m *Monitor) FetchAndStoreMatch(ctx context.Context, matchID string) error {
	return m.fetchAndStoreMatch(ctx, matchID, m.fetchDelays)
}

// fetchAndStoreMatch は指定した遅延リストで FetchAndStoreMatch の本体処理を行います。
// SyncRecentCustomMatches は初回待機なしの syncDelays() で呼びます。
func (m *Monitor) fetchAndStoreMatch(ctx context.Context, matchID string, delays []time.Duration) error {
	if m == nil || m.api == nil || m.st == nil {
		return errors.New("monitor: api/store が未初期化です")
	}
	if strings.TrimSpace(matchID) == "" {
		return errors.New("monitor: matchID が空です")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !m.tryBeginFetch(matchID) {
		m.emitEvent(Event{Kind: "match_skipped", MatchID: matchID, Title: "試合取得をスキップしました", Message: "すでに同じ試合を取得中です"})
		return nil
	}
	defer m.endFetch(matchID)

	if m.st.HasMatch(matchID) {
		m.emitEvent(Event{Kind: "match_skipped", MatchID: matchID, Title: "試合取得をスキップしました", Message: "すでに保存済みの試合です"})
		return nil
	}
	if ctx.Err() != nil {
		m.saveCancelledRecord(matchID)
		return ctx.Err()
	}
	if len(delays) == 0 {
		delays = m.fetchDelays
	}

	var lastErr error
	lastCode := 0
	for _, delay := range delays {
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				m.saveCancelledRecord(matchID)
				return ctx.Err()
			case <-t.C:
			}
		} else if ctx.Err() != nil {
			m.saveCancelledRecord(matchID)
			return ctx.Err()
		}

		raw, err := m.api.GetMatchDetails(ctx, matchID)
		if err == nil {
			return m.storeFetchedMatch(matchID, raw)
		}
		if ctx.Err() != nil {
			m.saveCancelledRecord(matchID)
			return ctx.Err()
		}
		lastErr = err
		lastCode = apiStatusCode(err)

		switch lastCode {
		case 403:
			// コーチ/観戦スロット: リトライしても無駄なため即中断。
			m.saveFailedRecord(matchID, coachForbiddenMessage)
			m.applySnapshot(func() { m.lastError = coachForbiddenMessage })
			m.emitEvent(Event{Kind: "coach_forbidden", MatchID: matchID, Title: "コーチ/観戦スロット", Message: coachForbiddenMessage})
			return err
		case 404:
			// 存在しない試合: 即時失敗（リトライしない）。
			failMsg := fmt.Sprintf("試合詳細が見つかりませんでした: %v", err)
			m.saveFailedRecord(matchID, failMsg)
			m.applySnapshot(func() { m.lastError = failMsg })
			m.emitEvent(Event{Kind: "match_failed", MatchID: matchID, Title: "試合詳細の取得に失敗しました", Message: failMsg})
			return err
		default:
			// 400（集計待ち）/429（レート制限）を含む一時障害は次の遅延で再試行する。
			continue
		}
	}

	// 遅延リストを使い切っても取得できなかった。
	var failMsg string
	if lastCode == 400 {
		failMsg = hiddenHistoryMessage
	} else if lastErr != nil {
		failMsg = fmt.Sprintf("試合詳細の取得に失敗しました: %v", lastErr)
	} else {
		failMsg = "試合詳細の取得に失敗しました"
	}
	m.saveFailedRecord(matchID, failMsg)
	m.emitEvent(Event{Kind: "match_failed", MatchID: matchID, Title: "試合詳細の取得に失敗しました", Message: failMsg})
	if lastErr != nil {
		return lastErr
	}
	return errors.New(failMsg)
}

func (m *Monitor) storeFetchedMatch(matchID string, raw []byte) error {
	identity := m.api.Identity()
	summary, err := riot.ExtractSummaryForPlayer(raw, identity.PUUID)
	if err != nil {
		failMsg := fmt.Sprintf("試合サマリーの抽出に失敗しました: %v", err)
		m.saveFailedRecord(matchID, failMsg)
		m.emitEvent(Event{Kind: "match_failed", MatchID: matchID, Title: "試合詳細の取得に失敗しました", Message: failMsg})
		return err
	}

	path, err := m.st.SaveRawMatch(matchID, raw)
	if err != nil {
		failMsg := fmt.Sprintf("試合詳細の保存に失敗しました: %v", err)
		m.saveFailedRecord(matchID, failMsg)
		m.emitEvent(Event{Kind: "match_failed", MatchID: matchID, Title: "試合詳細の取得に失敗しました", Message: failMsg})
		return err
	}

	customOnly := false
	hasRemote := false
	if m.cfg != nil {
		c := m.cfg.Get()
		customOnly = c.CustomOnly
		hasRemote = m.cfg.HasRemote()
	}

	status := store.StatusLocalOnly
	if customOnly && !summary.IsCustom {
		status = store.StatusSkippedNonCustom
	} else if hasRemote {
		status = store.StatusPending
	}

	rec := store.MatchRecord{
		MatchID:            matchID,
		CapturedAt:         time.Now().UTC(),
		MapID:              summary.MapID,
		MapName:            summary.MapName,
		QueueID:            summary.QueueID,
		ProvisioningFlowID: summary.ProvisioningFlowID,
		GameMode:           summary.GameMode,
		IsCustom:           summary.IsCustom,
		ScoreText:          summary.ScoreText,
		DurationSec:        summary.DurationSec,
		LocalPath:          path,
		UploaderPUUID:      identity.PUUID,
		Region:             identity.Region,
		Shard:              identity.Shard,
		Status:             status,
		UpdatedAt:          time.Now().UTC(),
	}
	if err := m.st.UpsertRecord(rec); err != nil {
		// SaveRawMatch 成功後に Upsert が失敗した場合、宙吊りにしないよう
		// ログ・失敗レコード保存・孤児 raw の掃除・イベント・エラー返却で上位へ通知する。
		m.logf("monitor: UpsertRecord failed after SaveRawMatch match=%s path=%s err=%v", matchID, path, err)
		m.saveFailedRecord(matchID, fmt.Sprintf("試合レコードの保存に失敗しました: %v", err))
		// ベストエフォートで孤児 raw を掃除します（台帳に載っていない raw を残さない）。
		// DeleteRawMatch は成功時に台帳上の LocalPath もクリアします。
		if delErr := m.st.DeleteRawMatch(matchID); delErr != nil {
			m.logf("monitor: DeleteRawMatch failed after UpsertRecord failure match=%s err=%v", matchID, delErr)
		}
		m.emitEvent(Event{Kind: "match_failed", MatchID: matchID, Title: "試合詳細の取得に失敗しました", Message: fmt.Sprintf("試合レコードの保存に失敗しました: %v", err)})
		return fmt.Errorf("monitor: save record: %w", err)
	}

	if status == store.StatusSkippedNonCustom {
		m.emitEvent(Event{Kind: "match_skipped", MatchID: matchID, Title: "試合をスキップしました",
			Message: "カスタム以外の試合のためアップロード対象外です"})
		return nil
	}

	if status == store.StatusPending && m.up != nil {
		m.up.Wake()
	}
	title := "試合を保存しました"
	message := "試合詳細をローカルに保存しました"
	if summary.MapName != "" || summary.ScoreText != "" {
		message = fmt.Sprintf("%s %s", strings.TrimSpace(summary.MapName), strings.TrimSpace(summary.ScoreText))
	}
	m.emitEvent(Event{Kind: "match_saved", MatchID: matchID, Title: title, Message: strings.TrimSpace(message)})
	return nil
}

// SyncRecentCustomMatches は履歴から未保存のカスタム試合を取得・保存します。
func (m *Monitor) SyncRecentCustomMatches(ctx context.Context, limit int) (SyncResult, error) {
	if m == nil || m.api == nil || m.st == nil {
		return SyncResult{}, errors.New("monitor: api/store が未初期化です")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	connected := false
	if m.api.IsConnected() {
		connected = true
	} else if m.Snapshot().Connected {
		connected = true
	}
	if !connected {
		return SyncResult{}, errors.New("Riot クライアントに接続されていません。VALORANT を起動して接続してから再試行してください")
	}
	if limit <= 0 {
		limit = 20
	}
	entries, err := m.api.GetRecentCustomMatches(ctx, limit)
	if err != nil {
		if ctx.Err() != nil {
			return SyncResult{}, ctx.Err()
		}
		return SyncResult{}, fmt.Errorf("monitor: カスタム試合履歴の取得に失敗しました: %w", err)
	}

	result := SyncResult{Checked: len(entries)}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		matchID := strings.TrimSpace(entry.MatchID)
		if matchID == "" {
			result.Skipped++
			continue
		}
		if m.st.HasMatch(matchID) {
			result.Skipped++
			continue
		}
		// 既に取得中は Fetched ではなく Skipped として集計する。
		alreadyFetching := false
		for _, id := range m.Snapshot().FetchingMatchIDs {
			if id == matchID {
				alreadyFetching = true
				break
			}
		}
		if alreadyFetching {
			result.Skipped++
			continue
		}
		// 過去試合の一括同期では段階待機を挟まない専用パスを使います。
		err := m.fetchAndStoreMatch(ctx, matchID, m.syncDelays())
		if err != nil {
			if ctx.Err() != nil {
				result.Failed++
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", matchID, err))
				return result, ctx.Err()
			}
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", matchID, err))
			continue
		}
		// fetchAndStoreMatch はスキップ時も nil を返すため、最終状態で集計する。
		rec, ok := m.st.GetRecord(matchID)
		if !ok {
			// レコードが無い場合は取得スキップ（取得中競合等）とみなす。
			result.Skipped++
		} else if rec.Status == store.StatusSkippedNonCustom {
			result.Skipped++
		} else if ok && rec.Status == store.StatusFailed {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %s", matchID, rec.LastError))
		} else {
			result.Fetched++
		}
	}
	return result, nil
}
