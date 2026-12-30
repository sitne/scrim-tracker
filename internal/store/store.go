package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// UploadStatus はアップロード状態です。
type UploadStatus string

const (
	StatusLocalOnly        UploadStatus = "local_only"
	StatusPending          UploadStatus = "pending"
	StatusUploading        UploadStatus = "uploading"
	StatusUploaded         UploadStatus = "uploaded"
	StatusDuplicate        UploadStatus = "duplicate"
	StatusSkippedNonCustom UploadStatus = "skipped_non_custom"
	StatusRejected         UploadStatus = "rejected"
	StatusAuthError        UploadStatus = "auth_error"
	StatusFailed           UploadStatus = "failed"
)

// MatchRecord は 1 試合分のメタデータ + アップロード状態です。
type MatchRecord struct {
	MatchID            string       `json:"matchId"`
	CapturedAt         time.Time    `json:"capturedAt"`
	MapID              string       `json:"mapId"`
	MapName            string       `json:"mapName"`
	QueueID            string       `json:"queueId"`
	ProvisioningFlowID string       `json:"provisioningFlowId"`
	GameMode           string       `json:"gameMode"`
	IsCustom           bool         `json:"isCustom"`
	ScoreText          string       `json:"scoreText"`
	DurationSec        int          `json:"durationSec"`
	LocalPath          string       `json:"localPath"`
	UploaderPUUID      string       `json:"uploaderPuuid"`
	Region             string       `json:"region"`
	Shard              string       `json:"shard"`
	Status             UploadStatus `json:"status"`
	Attempts           int          `json:"attempts"`
	NextRetryAt        *time.Time   `json:"nextRetryAt,omitempty"`
	LastError          string       `json:"lastError,omitempty"`
	ServerMessageID    string       `json:"serverMessageId,omitempty"`
	UpdatedAt          time.Time    `json:"updatedAt"`
}

// SummaryStats はレコード件数の集計です。
type SummaryStats struct {
	Total     int `json:"total"`
	Uploaded  int `json:"uploaded"`
	Pending   int `json:"pending"`
	Failed    int `json:"failed"`
	LocalOnly int `json:"localOnly"`
}

// Store は <dataDir>/records.json と <dataDir>/matches/<matchId>.json を管理します。
// 全操作スレッドセーフで、全ファイル書き込みは原子的 (.tmp → Rename) です。
type Store struct {
	mu          sync.RWMutex
	dataDir     string
	matchesDir  string
	recordsPath string
	records     map[string]MatchRecord
}

var windowsReservedNames = func() map[string]bool {
	m := map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}
	for i := 1; i <= 9; i++ {
		m[fmt.Sprintf("COM%d", i)] = true
		m[fmt.Sprintf("LPT%d", i)] = true
	}
	return m
}()

// validateMatchID はパストラバーサル防止のため [A-Za-z0-9_-] のみを許可します。
// 長さ上限 128 と Windows 予約デバイス名も拒否します。
func validateMatchID(matchID string) error {
	if matchID == "" {
		return errors.New("store: matchID is empty")
	}
	if len(matchID) > 128 {
		return fmt.Errorf("store: invalid matchID %q: too long", matchID)
	}
	if windowsReservedNames[strings.ToUpper(matchID)] {
		return fmt.Errorf("store: invalid matchID %q: reserved device name", matchID)
	}
	for _, r := range matchID {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			// ok
		default:
			return fmt.Errorf("store: invalid matchID %q", matchID)
		}
	}
	return nil
}

func cloneTimePtr(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneRecord(rec MatchRecord) MatchRecord {
	rec.NextRetryAt = cloneTimePtr(rec.NextRetryAt)
	return rec
}

// New は Store を作り、<dataDir>/matches を作成し records.json をロードします。
// 起動時に StatusUploading のまま残っていたレコードは StatusPending に回復します。
func New(dataDir string) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("store: dataDir is empty")
	}
	s := &Store{
		dataDir:     dataDir,
		matchesDir:  filepath.Join(dataDir, "matches"),
		recordsPath: filepath.Join(dataDir, "records.json"),
		records:     make(map[string]MatchRecord),
	}
	if err := os.MkdirAll(s.matchesDir, 0o755); err != nil {
		return nil, fmt.Errorf("store: create matches dir: %w", err)
	}
	recovered, err := s.load()
	if err != nil {
		return nil, err
	}
	if recovered {
		if err := s.persistLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) load() (recovered bool, err error) {
	data, err := os.ReadFile(s.recordsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("store: read records: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return false, nil
	}
	var list []MatchRecord
	if err := json.Unmarshal(data, &list); err != nil {
		// map 形式 {matchId: record} にもフォールバックする。
		var m map[string]MatchRecord
		if err2 := json.Unmarshal(data, &m); err2 != nil {
			// 破損時は <path>.corrupt-<unixts> へ退避し空台帳で安全起動する。
			corruptPath := fmt.Sprintf("%s.corrupt-%d", s.recordsPath, time.Now().Unix())
			_ = os.Rename(s.recordsPath, corruptPath)
			s.records = make(map[string]MatchRecord)
			return false, nil
		}
		for id, rec := range m {
			rec.MatchID = id
			if validateMatchID(id) != nil {
				continue
			}
			s.records[id] = cloneRecord(rec)
		}
	} else {
		for _, rec := range list {
			if validateMatchID(rec.MatchID) != nil {
				continue
			}
			s.records[rec.MatchID] = cloneRecord(rec)
		}
	}
	now := time.Now().UTC()
	for id, rec := range s.records {
		if rec.Status == StatusUploading {
			rec.Status = StatusPending
			rec.UpdatedAt = now
			s.records[id] = rec
			recovered = true
		}
	}
	return recovered, nil
}

func cloneRecordsMap(in map[string]MatchRecord) map[string]MatchRecord {
	out := make(map[string]MatchRecord, len(in))
	for k, v := range in {
		out[k] = cloneRecord(v)
	}
	return out
}

// writeFileAtomic は CreateTemp → Write → Sync → Close → Rename で原子的書き込みをします。
// Windows では 0600 は DACL を設定しないため、保護はユーザーディレクトリの ACL に依存します。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*.tmp")
	if err != nil {
		return fmt.Errorf("store: create temp: %w", err)
	}
	tmpPath := tmp.Name()
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpPath)
	}()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("store: write tmp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("store: sync tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return fmt.Errorf("store: close tmp: %w", err)
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("store: rename tmp: %w", err)
	}
	return nil
}

// persistLocked は現在の s.records を原子的書き込みします。呼び出し側は書きロック保持が前提です。
func (s *Store) persistLocked() error {
	return s.persistRecordsLocked(s.records)
}

// persistRecordsLocked は与えたスナップショットを原子的書き込みします（メモリは変更しません）。
func (s *Store) persistRecordsLocked(records map[string]MatchRecord) error {
	list := make([]MatchRecord, 0, len(records))
	for _, rec := range records {
		list = append(list, rec)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CapturedAt.Equal(list[j].CapturedAt) {
			return list[i].CapturedAt.Before(list[j].CapturedAt)
		}
		return list[i].MatchID < list[j].MatchID
	})
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return fmt.Errorf("store: marshal records: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(s.recordsPath, data)
}

// DeleteRawMatch は raw JSON ファイルを削除します。未存在でも nil を返します。
// ファイル削除に成功したら、台帳上のレコードの LocalPath もクリアして
// 永続化します（削除後に古い LocalPath が残らないようにします）。
func (s *Store) DeleteRawMatch(matchID string) error {
	if err := validateMatchID(matchID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removeErr := os.Remove(s.rawPath(matchID))
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("store: delete raw match: %w", removeErr)
	}
	// ファイルは存在しないか削除済み。台帳レコードがあれば LocalPath を
	// クリアして永続化する（メモリ同期更新も persist 成功後に行う）。
	rec, ok := s.records[matchID]
	if !ok || rec.LocalPath == "" {
		return nil
	}
	next := cloneRecordsMap(s.records)
	rec.LocalPath = ""
	rec.UpdatedAt = time.Now().UTC()
	next[matchID] = rec
	if err := s.persistRecordsLocked(next); err != nil {
		return fmt.Errorf("store: delete raw match: %w", err)
	}
	s.records = next
	return nil
}

// MatchesDir は raw JSON を保存するディレクトリを返します。
func (s *Store) MatchesDir() string {
	return s.matchesDir
}

func (s *Store) rawPath(matchID string) string {
	return filepath.Join(s.matchesDir, matchID+".json")
}

func (s *Store) hasRawFile(matchID string) bool {
	_, err := os.Stat(s.rawPath(matchID))
	return err == nil
}

// HasMatch は台帳 records に存在し StatusFailed でない場合のみ true です。
// 台帳に載っていない孤児 raw ファイルだけでは true を返しません
// （保存途中障害で残った孤児 raw によって再取得がスキップされるのを防ぎます）。
func (s *Store) HasMatch(matchID string) bool {
	if err := validateMatchID(matchID); err != nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.records[matchID]
	return ok && rec.Status != StatusFailed
}

// SaveRawMatch は raw JSON を原子的書き込みし、保存先パスを返します。
func (s *Store) SaveRawMatch(matchID string, rawJSON []byte) (string, error) {
	if err := validateMatchID(matchID); err != nil {
		return "", err
	}
	if len(rawJSON) == 0 {
		return "", errors.New("store: raw JSON is empty")
	}
	if !json.Valid(rawJSON) {
		return "", errors.New("store: raw JSON is not valid JSON")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.matchesDir, 0o755); err != nil {
		return "", fmt.Errorf("store: create matches dir: %w", err)
	}
	path := s.rawPath(matchID)
	if err := writeFileAtomic(path, rawJSON); err != nil {
		return "", err
	}
	return path, nil
}

// ReadRawMatch は raw JSON を読みます。
func (s *Store) ReadRawMatch(matchID string) ([]byte, error) {
	if err := validateMatchID(matchID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, err := os.ReadFile(s.rawPath(matchID))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// UpsertRecord はレコードを挿入/更新して records.json に保存します。
func (s *Store) UpsertRecord(rec MatchRecord) error {
	if err := validateMatchID(rec.MatchID); err != nil {
		return err
	}
	rec = cloneRecord(rec)
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = time.Now().UTC()
	}
	if rec.Status == "" {
		rec.Status = StatusLocalOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneRecordsMap(s.records)
	next[rec.MatchID] = rec
	if err := s.persistRecordsLocked(next); err != nil {
		return err
	}
	s.records = next
	return nil
}

// GetRecord はレコードと存在有無を返します。
func (s *Store) GetRecord(matchID string) (MatchRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.records[matchID]
	if !ok {
		return MatchRecord{}, false
	}
	return cloneRecord(rec), true
}

// ListRecords は CapturedAt 降順でレコードを返します。limit<=0 で全件です。
func (s *Store) ListRecords(limit int) []MatchRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := make([]MatchRecord, 0, len(s.records))
	for _, rec := range s.records {
		list = append(list, cloneRecord(rec))
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CapturedAt.Equal(list[j].CapturedAt) {
			return list[i].CapturedAt.After(list[j].CapturedAt)
		}
		return list[i].MatchID < list[j].MatchID
	})
	if limit > 0 && limit < len(list) {
		list = list[:limit]
	}
	return list
}

// DuePendingRecords はアップロード期限到来済みの Pending を CapturedAt 昇順で返します。
func (s *Store) DuePendingRecords(now time.Time) []MatchRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var list []MatchRecord
	for _, rec := range s.records {
		if rec.Status != StatusPending {
			continue
		}
		if rec.NextRetryAt != nil && rec.NextRetryAt.After(now) {
			continue
		}
		list = append(list, cloneRecord(rec))
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CapturedAt.Equal(list[j].CapturedAt) {
			return list[i].CapturedAt.Before(list[j].CapturedAt)
		}
		return list[i].MatchID < list[j].MatchID
	})
	return list
}

// RequeueUploadable は LocalOnly / AuthError のうち条件を満たすものを Pending に戻し、件数を返します。
func (s *Store) RequeueUploadable(customOnly bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	count := 0
	next := cloneRecordsMap(s.records)
	for id, rec := range next {
		if rec.Status != StatusLocalOnly && rec.Status != StatusAuthError {
			continue
		}
		if customOnly && !rec.IsCustom {
			continue
		}
		if !s.hasRawFile(id) {
			continue
		}
		rec.Status = StatusPending
		rec.NextRetryAt = nil
		rec.UpdatedAt = now
		next[id] = rec
		count++
	}
	if count == 0 {
		return 0, nil
	}
	if err := s.persistRecordsLocked(next); err != nil {
		return 0, err
	}
	s.records = next
	return count, nil
}

// RequeueMatch は単一レコードを Pending に戻します。raw JSON の存在が必要です。
func (s *Store) RequeueMatch(matchID string) error {
	if err := validateMatchID(matchID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[matchID]
	if !ok {
		return fmt.Errorf("store: record %q not found", matchID)
	}
	if !s.hasRawFile(matchID) {
		return fmt.Errorf("store: raw JSON for %q not found", matchID)
	}
	next := cloneRecordsMap(s.records)
	rec.Status = StatusPending
	rec.NextRetryAt = nil
	rec.LastError = ""
	rec.UpdatedAt = time.Now().UTC()
	next[matchID] = rec
	if err := s.persistRecordsLocked(next); err != nil {
		return err
	}
	s.records = next
	return nil
}

// MarkUploading はレコードを Uploading にします。
func (s *Store) MarkUploading(matchID string) error {
	if err := validateMatchID(matchID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[matchID]
	if !ok {
		return fmt.Errorf("store: record %q not found", matchID)
	}
	next := cloneRecordsMap(s.records)
	rec.Status = StatusUploading
	rec.UpdatedAt = time.Now().UTC()
	next[matchID] = rec
	if err := s.persistRecordsLocked(next); err != nil {
		return err
	}
	s.records = next
	return nil
}

// MarkUploadResult はアップロード結果を反映します。
// serverMsgID が空でない場合のみ ServerMessageID を上書きし、
// lastErr と nextRetry はそのまま反映 (nil/空ならクリア) します。
func (s *Store) MarkUploadResult(matchID string, status UploadStatus, serverMsgID, lastErr string, nextRetry *time.Time, incAttempt bool) error {
	if err := validateMatchID(matchID); err != nil {
		return err
	}
	if status == "" {
		return errors.New("store: status is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[matchID]
	if !ok {
		return fmt.Errorf("store: record %q not found", matchID)
	}
	rec.Status = status
	if serverMsgID != "" {
		rec.ServerMessageID = serverMsgID
	}
	rec.LastError = lastErr
	rec.NextRetryAt = cloneTimePtr(nextRetry)
	if incAttempt {
		rec.Attempts++
	}
	rec.UpdatedAt = time.Now().UTC()
	nextMap := cloneRecordsMap(s.records)
	nextMap[matchID] = rec
	if err := s.persistRecordsLocked(nextMap); err != nil {
		return err
	}
	s.records = nextMap
	return nil
}

// Stats はレコード件数の集計を返します。
func (s *Store) Stats() SummaryStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := SummaryStats{Total: len(s.records)}
	for _, rec := range s.records {
		switch rec.Status {
		case StatusUploaded:
			st.Uploaded++
		case StatusPending:
			st.Pending++
		case StatusFailed:
			st.Failed++
		case StatusLocalOnly:
			st.LocalOnly++
		}
	}
	return st
}
