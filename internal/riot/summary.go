package riot

import (
	"encoding/json"
	"fmt"
	"strings"
)

// MatchSummary は match-details JSON から抽出した試合サマリーです。
type MatchSummary struct {
	MatchID            string
	MapID              string
	MapName            string
	QueueID            string
	ProvisioningFlowID string
	GameMode           string
	IsCustom           bool
	ScoreText          string
	DurationSec        int
}

// mapDisplayNames は内部マップIDの末尾セグメント -> 表示名 の対応です（小文字キー）。
var mapDisplayNames = map[string]string{
	"ascent":        "Ascent",
	"duality":       "Bind",
	"triad":         "Haven",
	"bonsai":        "Split",
	"port":          "Icebox",
	"foxtrot":       "Breeze",
	"canyon":        "Fracture",
	"pitt":          "Pearl",
	"jam":           "Lotus",
	"juliett":       "Sunset",
	"infinity":      "Abyss",
	"rook":          "Corrode",
	"hurm_alley":    "District",
	"hurm_bowl":     "Kasbah",
	"hurm_yard":     "Piazza",
	"hurm_helix":    "Drift",
	"hurm_hightide": "Glitch",
	"range":         "The Range",
}

// MapDisplayName は内部マップID（パス）から表示名に変換します。
// 未知のマップについては末尾セグメントをそのまま返します。
func MapDisplayName(mapID string) string {
	if strings.TrimSpace(mapID) == "" {
		return ""
	}
	seg := mapID
	if idx := strings.LastIndex(seg, "/"); idx >= 0 {
		seg = seg[idx+1:]
	}
	seg = strings.TrimSpace(seg)
	if name, ok := mapDisplayNames[strings.ToLower(seg)]; ok {
		return name
	}
	return seg
}

// ExtractSummary は match-details JSON から MatchSummary を抽出します。
// モード依存の null / 欠落フィールドがあってもエラーにしません。
func ExtractSummary(rawJSON []byte) (MatchSummary, error) {
	return extractSummary(rawJSON, "")
}

// ExtractSummaryForPlayer は puuid の選手のチームを左側にしたスコアで抽出します。
// 本人の teamId の roundsWon を左側にして "13 - 11" 形式の ScoreText を作ります。
// 選手が見つからない場合は ExtractSummary と同じ（降順）スコアになります。
func ExtractSummaryForPlayer(rawJSON []byte, puuid string) (MatchSummary, error) {
	return extractSummary(rawJSON, puuid)
}

func extractSummary(rawJSON []byte, puuid string) (MatchSummary, error) {
	var root map[string]any
	if err := json.Unmarshal(rawJSON, &root); err != nil {
		return MatchSummary{}, fmt.Errorf("parse match details: %w", err)
	}
	mi := getMap(root, "matchInfo")
	// matchInfo が無ければ top-level を見る。
	src := mi
	if src == nil {
		src = root
	}

	s := MatchSummary{
		MatchID:            firstString(src, root, "matchId", "matchID", "MatchID"),
		MapID:              firstString(src, root, "mapId", "MapID", "mapID"),
		QueueID:            firstString(src, root, "queueID", "queueId", "QueueID"),
		ProvisioningFlowID: firstString(src, root, "provisioningFlowID", "ProvisioningFlowID", "provisioningFlowId"),
		GameMode:           firstString(src, root, "gameMode", "GameMode", "mode"),
	}
	s.MapName = MapDisplayName(s.MapID)
	s.DurationSec = extractDurationSec(src, root)
	s.IsCustom = isCustomMatch(s)
	s.ScoreText = extractScoreText(root, puuid)
	return s, nil
}

func firstString(primary, fallback map[string]any, keys ...string) string {
	if v := getStringAny(primary, keys...); v != "" {
		return v
	}
	if fallback != nil {
		return getStringAny(fallback, keys...)
	}
	return ""
}

func extractDurationSec(primary, fallback map[string]any) int {
	// 秒単位: gameLength
	for _, src := range []map[string]any{primary, fallback} {
		if src == nil {
			continue
		}
		if n, ok := getNumber(src, "gameLength", "gameLengthSec", "durationSec", "durationSeconds"); ok {
			return int(n)
		}
	}
	// ミリ秒単位: gameLengthMillis 等
	for _, src := range []map[string]any{primary, fallback} {
		if src == nil {
			continue
		}
		if n, ok := getNumber(src, "gameLengthMillis", "gameLengthInMillis", "durationMillis", "matchDurationMillis", "gameDurationMillis"); ok {
			return int(n) / 1000
		}
	}
	return 0
}

func getNumber(m map[string]any, keys ...string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			switch n := v.(type) {
			case float64:
				return n, true
			case int:
				return float64(n), true
			case int64:
				return float64(n), true
			case json.Number:
				f, err := n.Float64()
				if err == nil {
					return f, true
				}
			}
		}
	}
	// 大小文字無視
	lower := make(map[string]any, len(m))
	for k, v := range m {
		lower[strings.ToLower(k)] = v
	}
	for _, k := range keys {
		if v, ok := lower[strings.ToLower(k)]; ok {
			if n, ok := v.(float64); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func isCustomMatch(s MatchSummary) bool {
	if strings.EqualFold(s.ProvisioningFlowID, "CustomGame") {
		return true
	}
	gm := strings.ToLower(s.GameMode)
	if strings.Contains(gm, "shootingrange") {
		return false
	}
	if strings.Contains(gm, "npe") {
		return false
	}
	if strings.Contains(strings.ToLower(s.MapID), "/range") {
		return false
	}
	return s.QueueID == ""
}

type teamScore struct {
	TeamID    string
	RoundsWon int
}

func parseTeams(root map[string]any) []teamScore {
	raw, ok := root["teams"]
	if !ok {
		// 大小文字無視で探す
		for k, v := range root {
			if strings.EqualFold(k, "teams") {
				raw = v
				ok = true
				break
			}
		}
	}
	if !ok {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var teams []teamScore
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		tid := getStringAny(m, "teamId", "teamID", "TeamID")
		won := 0
		if n, ok := getNumber(m, "roundsWon", "RoundsWon"); ok {
			won = int(n)
		}
		teams = append(teams, teamScore{TeamID: tid, RoundsWon: won})
	}
	return teams
}

func extractScoreText(root map[string]any, puuid string) string {
	teams := parseTeams(root)
	if len(teams) != 2 {
		if len(teams) == 0 {
			return ""
		}
		// 1 チームのみ等：そのまま返す。
		return fmt.Sprintf("%d", teams[0].RoundsWon)
	}
	// 本人が指定されていれば本人のチームを左へ。
	if puuid != "" {
		if myTeam := findPlayerTeamID(root, puuid); myTeam != "" {
			for i, t := range teams {
				if strings.EqualFold(t.TeamID, myTeam) {
					other := teams[1-i]
					return fmt.Sprintf("%d - %d", t.RoundsWon, other.RoundsWon)
				}
			}
		}
	}
	// 降順（勝っている方を左）。
	a, b := teams[0].RoundsWon, teams[1].RoundsWon
	if b > a {
		a, b = b, a
	}
	return fmt.Sprintf("%d - %d", a, b)
}

func findPlayerTeamID(root map[string]any, puuid string) string {
	raw, ok := root["players"]
	if !ok {
		for k, v := range root {
			if strings.EqualFold(k, "players") {
				raw = v
				ok = true
				break
			}
		}
	}
	if !ok {
		return ""
	}
	arr, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		pp := getStringAny(m, "puuid", "PUUID", "subject", "Subject", "playerId")
		if strings.EqualFold(pp, puuid) {
			return getStringAny(m, "teamId", "teamID", "TeamID")
		}
	}
	return ""
}
