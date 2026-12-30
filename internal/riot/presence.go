package riot

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// LoopState はプレイヤーの現在のループ状態です。
type LoopState string

const (
	StateDisconnected LoopState = "DISCONNECTED"
	StateMenus        LoopState = "MENUS"
	StatePregame      LoopState = "PREGAME"
	StateInGame       LoopState = "INGAME"
)

// PresenceInfo は自分のプレゼンス情報です。
type PresenceInfo struct {
	State        LoopState
	MatchID      string
	RawLoopState string
}

// normalizeLoopState は未知の文字列も大文字化して正規化します。
// INGAME / PREGAME / MENUS / DISCONNECTED 以外は StateMenus とします。
func normalizeLoopState(raw string) LoopState {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "IN_GAME", "INGAME")
	s = strings.ReplaceAll(s, "IN-GAME", "INGAME")
	s = strings.ReplaceAll(s, "PRE_GAME", "PREGAME")
	s = strings.ReplaceAll(s, "PRE-GAME", "PREGAME")
	switch s {
	case string(StateInGame):
		return StateInGame
	case string(StatePregame):
		return StatePregame
	case string(StateDisconnected):
		return StateDisconnected
	case string(StateMenus):
		return StateMenus
	default:
		// 部分一致も許容する（例: "someINGAMEthing" は想定しないが、含まれる場合）
		// 仕様では「それ以外は StateMenus」とするため完全一致のみを採用する。
		return StateMenus
	}
}

// decodeBase64Flex は標準 / RawStd / URL / RawURL の各エンコーディングで
// デコードを試みます。
func decodeBase64Flex(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty base64 input")
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	var lastErr error
	for _, enc := range encodings {
		b, err := enc.DecodeString(s)
		if err == nil {
			return b, nil
		}
		lastErr = err
	}
	// パディング不足を補って再試行するフォールバック。
	padded := s
	if m := len(padded) % 4; m != 0 {
		padded += strings.Repeat("=", 4-m)
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
		b, err := enc.DecodeString(padded)
		if err == nil {
			return b, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func getString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// getStringAny は大小文字違いのキーも含めて文字列を探します。
func getStringAny(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if s := getString(m, k); s != "" {
			return s
		}
	}
	// 大小文字無視で探す。
	lower := make(map[string]string, len(m))
	for k, v := range m {
		if s, ok := v.(string); ok {
			lower[strings.ToLower(k)] = s
		}
	}
	for _, k := range keys {
		if s, ok := lower[strings.ToLower(k)]; ok && s != "" {
			return s
		}
	}
	return ""
}

func getMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if v, ok := m[key]; ok {
		if sub, ok := v.(map[string]any); ok {
			return sub
		}
	}
	// 大小文字無視で探す。
	for k, v := range m {
		if strings.EqualFold(k, key) {
			if sub, ok := v.(map[string]any); ok {
				return sub
			}
		}
	}
	return nil
}

// ParsePresences は /chat/v4/presences のレスポンスから自分のプレゼンスを抽出します。
// 見つからない場合や private が null / 空の場合でもエラーにせず StateMenus を返します。
func ParsePresences(rawJSON []byte, myPUUID string) (PresenceInfo, error) {
	var envelope struct {
		Presences []struct {
			PUUID   string          `json:"puuid"`
			Private json.RawMessage `json:"private"`
		} `json:"presences"`
	}
	if err := json.Unmarshal(rawJSON, &envelope); err != nil {
		return PresenceInfo{}, fmt.Errorf("parse presences: %w", err)
	}

	var myPrivate json.RawMessage
	found := false
	for _, p := range envelope.Presences {
		if strings.EqualFold(p.PUUID, myPUUID) {
			myPrivate = p.Private
			found = true
			break
		}
	}
	if !found {
		return PresenceInfo{State: StateMenus}, nil
	}
	if len(myPrivate) == 0 || string(myPrivate) == "null" {
		return PresenceInfo{State: StateMenus}, nil
	}

	privMap, err := decodePrivate(myPrivate)
	if err != nil || privMap == nil {
		// private のデコード/パースに失敗してもエラーにせず MENUS 扱いにする。
		return PresenceInfo{State: StateMenus}, nil
	}
	return extractPresence(privMap), nil
}

func decodePrivate(raw json.RawMessage) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == `""` || trimmed == "null" {
		return nil, nil
	}
	// private が JSON オブジェクトとして直接渡されているケース。
	if strings.HasPrefix(trimmed, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
			return m, nil
		}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("private is not a string: %w", err)
	}
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	// Base64 でないプレーンな JSON 文字列の場合。
	candidate := strings.TrimSpace(s)
	if strings.HasPrefix(candidate, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(candidate), &m); err == nil {
			return m, nil
		}
	}
	decoded, err := decodeBase64Flex(candidate)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(decoded, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func extractPresence(m map[string]any) PresenceInfo {
	mpd := getMap(m, "matchPresenceData")
	ppd := getMap(m, "partyPresenceData")

	// ループ状態の優先順:
	//  1. sessionLoopState (top-level)
	//  2. matchPresenceData.sessionLoopState
	//  3. partyOwnerSessionLoopState (top-level)
	//  4. partyPresenceData.partyOwnerSessionLoopState
	rawState := getStringAny(m, "sessionLoopState")
	if rawState == "" && mpd != nil {
		rawState = getStringAny(mpd, "sessionLoopState")
	}
	if rawState == "" {
		rawState = getStringAny(m, "partyOwnerSessionLoopState")
	}
	if rawState == "" && ppd != nil {
		rawState = getStringAny(ppd, "partyOwnerSessionLoopState")
	}

	// matchId の優先順:
	//  1. matchPresenceData.matchId
	//  2. partyPresenceData.matchId
	//  3. top-level matchId
	matchID := ""
	if mpd != nil {
		matchID = getStringAny(mpd, "matchId", "matchID", "MatchID")
	}
	if matchID == "" && ppd != nil {
		matchID = getStringAny(ppd, "matchId", "matchID", "MatchID")
	}
	if matchID == "" {
		matchID = getStringAny(m, "matchId", "matchID", "MatchID")
	}

	info := PresenceInfo{
		MatchID:      matchID,
		RawLoopState: rawState,
	}
	if rawState == "" {
		info.State = StateMenus
	} else {
		info.State = normalizeLoopState(rawState)
	}
	return info
}
