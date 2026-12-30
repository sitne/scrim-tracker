package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// SetupCodePrefix は連携コードの先頭プレフィックスです。
const SetupCodePrefix = "vsa1_"

// SetupPayload は連携コード / 手動設定で受け渡すリモート接続情報です。
type SetupPayload struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	Label string `json:"label"`
}

// NormalizeEndpointURL はエンドポイント URL を検証・正規化します。
//
//   - https:// のみ許可。ただしホストが localhost / 127.0.0.1 の場合は http:// も許可。
//   - 末尾スラッシュは除去されます。
//   - 前後の空白はトリムされます。
func NormalizeEndpointURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("config: endpoint URL is empty")
	}
	u, err := url.Parse(s)
	if err != nil {
		// *url.Error は生 URL（userinfo 含む）を含むため包まない。
		return "", fmt.Errorf("config: invalid endpoint URL (scheme/host: %s)", endpointSchemeHost(s))
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	desc := endpointSchemeHost(s)
	if host == "" {
		return "", fmt.Errorf("config: endpoint URL has no host (scheme=%q)", scheme)
	}
	switch scheme {
	case "https":
		// ok
	case "http":
		if host != "localhost" && host != "127.0.0.1" {
			return "", fmt.Errorf("config: endpoint URL must use https (http is allowed only for localhost): %s", desc)
		}
	default:
		return "", fmt.Errorf("config: endpoint URL scheme must be https: %s", desc)
	}
	if u.User != nil {
		return "", fmt.Errorf("config: endpoint URL must not contain user info: %s", desc)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("config: endpoint URL must not contain query or fragment: %s", desc)
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

// endpointSchemeHost は userinfo・パス・クエリを含まず scheme/host のみを返します。
func endpointSchemeHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "unknown"
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "" && host == "" {
		return "unknown"
	}
	if host != "" {
		if u.Port() != "" {
			if scheme != "" {
				return scheme + "://" + host + ":" + u.Port()
			}
			return host + ":" + u.Port()
		}
		if scheme != "" {
			return scheme + "://" + host
		}
		return host
	}
	return scheme + "://"
}

// EncodeSetupCode は SetupPayload を `vsa1_<base64.RawURLEncoding(JSON)>` 形式にエンコードします。
func EncodeSetupCode(p SetupPayload) (string, error) {
	normalized, err := NormalizeEndpointURL(p.URL)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(p.Token)
	if token == "" {
		return "", errors.New("config: token is empty")
	}
	if err := ValidateToken(token); err != nil {
		return "", err
	}
	payload := SetupPayload{
		URL:   normalized,
		Token: token,
		Label: strings.TrimSpace(p.Label),
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("config: encode setup code: %w", err)
	}
	return SetupCodePrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// DecodeSetupCode は連携コードをデコードして検証・正規化します。
// 先頭末尾の空白・改行はトリムされます。
func DecodeSetupCode(code string) (SetupPayload, error) {
	s := strings.TrimSpace(code)
	if !strings.HasPrefix(s, SetupCodePrefix) {
		return SetupPayload{}, fmt.Errorf("config: setup code must start with %q", SetupCodePrefix)
	}
	enc := strings.TrimPrefix(s, SetupCodePrefix)
	if enc == "" {
		return SetupPayload{}, errors.New("config: setup code is empty")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		// パディング付き URLEncoding も許容する。
		raw, err = base64.URLEncoding.DecodeString(enc)
		if err != nil {
			return SetupPayload{}, fmt.Errorf("config: setup code is not valid base64: %w", err)
		}
	}
	var p SetupPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return SetupPayload{}, fmt.Errorf("config: setup code payload is not valid JSON: %w", err)
	}
	normalized, err := NormalizeEndpointURL(p.URL)
	if err != nil {
		return SetupPayload{}, err
	}
	token := strings.TrimSpace(p.Token)
	if token == "" {
		return SetupPayload{}, errors.New("config: token is empty")
	}
	if err := ValidateToken(token); err != nil {
		return SetupPayload{}, err
	}
	p.URL = normalized
	p.Token = token
	p.Label = strings.TrimSpace(p.Label)
	return p, nil
}
