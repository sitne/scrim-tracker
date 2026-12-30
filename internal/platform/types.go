// Package platform は OS 依存機能（システムトレイ、自動起動、単一インスタンス、
// URL/フォルダオープン、ランタイム情報ファイル）を提供する。
// 外部依存ゼロ、標準ライブラリ + syscall/unsafe のみで実装する。
package platform

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

// IconKind はトレイアイコンの状態種別。
type IconKind int

const (
	// IconIdle は VALORANT 待機中（スレートグレー）。
	IconIdle IconKind = iota
	// IconConnected は接続中（ティール/シアン）。
	IconConnected
	// IconInGame は試合中（VALORANT レッド #FF4655）。
	IconInGame
	// IconWorking は取得/送信中（アンバー）。
	IconWorking
	// IconError は認証エラー等（ローズ/オレンジ）。
	IconError
)

// String はデバッグ用の文字列表現を返す。
func (k IconKind) String() string {
	switch k {
	case IconIdle:
		return "idle"
	case IconConnected:
		return "connected"
	case IconInGame:
		return "in-game"
	case IconWorking:
		return "working"
	case IconError:
		return "error"
	default:
		return "idle"
	}
}

// TrayState はトレイの表示状態。
type TrayState struct {
	Icon       IconKind
	Tooltip    string
	StatusText string
	RemoteText string
	AutoStart  bool
}

// TrayCallbacks はトレイメニュー/クリック時に呼ばれるコールバック。
// nil のコールバックは無視される。コールバックはメッセージループを
// ブロックしないよう、必要に応じて呼び出し側で goroutine 等を検討すること
// （トレイ実装側はクリック系を非同期で呼ぶ）。
type TrayCallbacks struct {
	OnOpenUI          func()
	OnSyncRecent      func()
	OnOpenFolder      func()
	OnToggleAutoStart func(bool)
	OnQuit            func()
}

// RuntimeInfo は単一インスタンス用のランタイム情報ファイルの内容。
// 二重起動時に既存インスタンスの UIURL を開くために使う。
type RuntimeInfo struct {
	PID       int       `json:"pid"`
	UIURL     string    `json:"ui_url"`
	StartedAt time.Time `json:"started_at"`
}

// runtimeInfoFileName は dataDir 内のランタイム情報ファイル名。
const runtimeInfoFileName = "runtime.json"

func runtimeInfoPath(dataDir string) string {
	return filepath.Join(dataDir, runtimeInfoFileName)
}

// WriteRuntimeInfo はランタイム情報を原子的書き込みで保存する。
// 同じディレクトリ内のテンポラリファイルに書いて rename する。
func WriteRuntimeInfo(dataDir string, info RuntimeInfo) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	final := runtimeInfoPath(dataDir)
	tmp, err := os.CreateTemp(dataDir, "runtime-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// 失敗時はテンポラリを掃除する。
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, final); err != nil {
		cleanup()
		return err
	}
	return nil
}

// ReadRuntimeInfo はランタイム情報を読み込む。
// UIURL が非空で http://127.0.0.1:<port> / http://localhost:<port> 以外の場合はクリアします。
func ReadRuntimeInfo(dataDir string) (RuntimeInfo, error) {
	var info RuntimeInfo
	data, err := os.ReadFile(runtimeInfoPath(dataDir))
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return RuntimeInfo{}, err
	}
	if info.UIURL != "" && !isLoopbackUIURL(info.UIURL) {
		info.UIURL = ""
	}
	return info, nil
}

// isLoopbackUIURL は UIURL が http://127.0.0.1:<port> または http://localhost:<port>
// （任意で末尾 "/" のみ許可）であるかを検証します。
func isLoopbackUIURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" {
		return false
	}
	portStr := u.Port()
	if portStr == "" {
		return false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return false
	}
	// ホスト表記が想定通りか（SplitHostPort でポート必須を確認）。
	if _, _, err := net.SplitHostPort(u.Host); err != nil {
		return false
	}
	return true
}

// encodeUTF16NUL は文字列を NUL 終端付き UTF-16LE ([]uint16) にエンコードします。
// 非 ASCII 文字を含む場合でも RegSetValueExW 等の cb は len(data)*2 ではなく
// この結果のバイト長で正確に計算する必要があります。
func encodeUTF16NUL(s string) []uint16 {
	u16 := utf16.Encode([]rune(s))
	out := make([]uint16, len(u16)+1)
	copy(out, u16)
	return out
}

// utf16ByteLen は NUL 終端込みの UTF-16 バイト長を返します。
func utf16ByteLen(s string) uint32 {
	return uint32(len(encodeUTF16NUL(s)) * 2)
}

// hasForbiddenURLChars は空白・制御文字・" を含むかを返します。
func hasForbiddenURLChars(s string) bool {
	for _, rn := range s {
		if rn == '"' || unicode.IsSpace(rn) || unicode.IsControl(rn) {
			return true
		}
	}
	return false
}

// validateAndNormalizeHTTPURL は http/https URL を検証し、正規化済み文字列を返します。
func validateAndNormalizeHTTPURL(rawURL string) (string, error) {
	if rawURL == "" {
		return "", fmt.Errorf("open: URL is empty")
	}
	if hasForbiddenURLChars(rawURL) {
		return "", fmt.Errorf("open: URL contains forbidden characters")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("open: invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("open: unsupported URL scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("open: URL has no host")
	}
	return u.String(), nil
}

// validateAutoStartInput は appName/exePath の空チェックと禁止文字チェックを行います。
func validateAutoStartInput(appName string, enabled bool, exePath string) error {
	if strings.TrimSpace(appName) == "" {
		return fmt.Errorf("autostart: appName is empty")
	}
	if strings.ContainsRune(appName, '"') || strings.ContainsRune(appName, '\x00') {
		return fmt.Errorf("autostart: appName contains forbidden characters")
	}
	if enabled && strings.TrimSpace(exePath) == "" {
		return fmt.Errorf("autostart: exePath is empty")
	}
	if strings.ContainsRune(exePath, '"') || strings.ContainsRune(exePath, '\x00') {
		return fmt.Errorf("autostart: exePath contains forbidden characters")
	}
	return nil
}

// RemoveRuntimeInfo はランタイム情報ファイルを削除する（存在しなくてもよい）。
func RemoveRuntimeInfo(dataDir string) {
	_ = os.Remove(runtimeInfoPath(dataDir))
}

// --- アイコン生成 ---

const (
	iconSize      = 32
	iconHeaderLen = 6 + 16 // ICONDIR + ICONDIRENTRY
	bitmapHdrLen  = 40     // BITMAPINFOHEADER
	pixelBytes    = iconSize * iconSize * 4
	andMaskBytes  = iconSize * 4                             // 1bpp, 32px = 4 bytes/row
	iconImageLen  = bitmapHdrLen + pixelBytes + andMaskBytes // 4264
	totalIconLen  = iconHeaderLen + iconImageLen             // 4286
)

// iconColor は IconKind ごとの背景色 (R,G,B)。
func iconColor(kind IconKind) (r, g, b uint8) {
	switch kind {
	case IconConnected:
		return 0x14, 0xB8, 0xA6 // ティール
	case IconInGame:
		return 0xFF, 0x46, 0x55 // VALORANT レッド
	case IconWorking:
		return 0xF5, 0x9E, 0x0B // アンバー
	case IconError:
		return 0xFF, 0x6B, 0x35 // ローズ/オレンジ
	case IconIdle:
		fallthrough
	default:
		return 0x5B, 0x6B, 0x7A // スレートグレー
	}
}

// distToSegment は点 (px,py) から線分 (ax,ay)-(bx,by) までの距離。
func distToSegment(px, py, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	l2 := dx*dx + dy*dy
	t := 0.0
	if l2 > 0 {
		t = ((px-ax)*dx + (py-ay)*dy) / l2
		if t < 0 {
			t = 0
		} else if t > 1 {
			t = 1
		}
	}
	cx, cy := ax+t*dx, ay+t*dy
	return math.Hypot(px-cx, py-cy)
}

// insideBadge は角丸バッジ内かどうか（32x32、半径 8、余白 2）。
func insideBadge(x, y int) bool {
	const lo, hi, rad = 2.0, 29.0, 8.0
	fx, fy := float64(x), float64(y)
	if fx < lo || fx > hi || fy < lo || fy > hi {
		return false
	}
	// 四隅は円で切り取る。
	cx, cy := fx, fy
	switch {
	case fx < lo+rad && fy < lo+rad:
		cx, cy = lo+rad, lo+rad
	case fx > hi-rad && fy < lo+rad:
		cx, cy = hi-rad, lo+rad
	case fx < lo+rad && fy > hi-rad:
		cx, cy = lo+rad, hi-rad
	case fx > hi-rad && fy > hi-rad:
		cx, cy = hi-rad, hi-rad
	default:
		return true
	}
	return math.Hypot(fx-cx, fy-cy) <= rad
}

// isVMark は中央の白い "V" マーク内かどうか。
// V は (8,10)->(15.5,23) と (23,10)->(15.5,23) の2本の線分の太いストローク。
func isVMark(x, y int) bool {
	fx, fy := float64(x), float64(y)
	const halfWidth = 2.3
	d1 := distToSegment(fx, fy, 8, 10, 15.5, 23)
	d2 := distToSegment(fx, fy, 23, 10, 15.5, 23)
	return d1 <= halfWidth || d2 <= halfWidth
}

// BuildIconBytes は 32x32 の 32bpp RGBA ICO バイナリを純粋 Go で生成する。
// 構造: ICO ヘッダ 6B + ICONDIRENTRY 16B + BITMAPINFOHEADER 40B +
// BGRA ピクセル配列 (32*32*4, ボトムアップ) + ANDマスク (32*4)。
// 合計 4286 bytes。角丸バッジ + 中央の白い "V" マーク、背景色は kind 依存。
// バッジ外は透明 (alpha=0, ANDマスク=1)。
func BuildIconBytes(kind IconKind) []byte {
	br, bg, bb := iconColor(kind)
	out := make([]byte, totalIconLen)

	// ICONDIR
	binary.LittleEndian.PutUint16(out[0:], 0) // reserved
	binary.LittleEndian.PutUint16(out[2:], 1) // type = ICO
	binary.LittleEndian.PutUint16(out[4:], 1) // count

	// ICONDIRENTRY (offset 6)
	e := out[6:22]
	e[0] = iconSize
	e[1] = iconSize
	e[2] = 0                                 // color count
	e[3] = 0                                 // reserved
	binary.LittleEndian.PutUint16(e[4:], 1)  // planes
	binary.LittleEndian.PutUint16(e[6:], 32) // bit count
	binary.LittleEndian.PutUint32(e[8:], uint32(iconImageLen))
	binary.LittleEndian.PutUint32(e[12:], uint32(iconHeaderLen))

	// BITMAPINFOHEADER (offset 22)
	h := out[22:62]
	binary.LittleEndian.PutUint32(h[0:], bitmapHdrLen) // biSize
	binary.LittleEndian.PutUint32(h[4:], iconSize)     // biWidth
	// biHeight は XOR ビットマップ + AND マスクの 2 倍。
	binary.LittleEndian.PutUint32(h[8:], iconSize*2)
	binary.LittleEndian.PutUint16(h[12:], 1)  // biPlanes
	binary.LittleEndian.PutUint16(h[14:], 32) // biBitCount
	binary.LittleEndian.PutUint32(h[16:], 0)  // biCompression = BI_RGB
	binary.LittleEndian.PutUint32(h[20:], pixelBytes+andMaskBytes)
	// 残り (biXPelsPerMeter, biYPelsPerMeter, biClrUsed, biClrImportant) = 0

	// BGRA ピクセル配列 (ボトムアップ: 最下行から)
	pix := out[62 : 62+pixelBytes]
	for row := 0; row < iconSize; row++ {
		y := iconSize - 1 - row // トップダウン y
		for x := 0; x < iconSize; x++ {
			off := (row*iconSize + x) * 4
			if !insideBadge(x, y) {
				pix[off+0] = 0
				pix[off+1] = 0
				pix[off+2] = 0
				pix[off+3] = 0 // 透明
				continue
			}
			if isVMark(x, y) {
				pix[off+0] = 0xFF // B
				pix[off+1] = 0xFF // G
				pix[off+2] = 0xFF // R
				pix[off+3] = 0xFF
			} else {
				pix[off+0] = bb
				pix[off+1] = bg
				pix[off+2] = br
				pix[off+3] = 0xFF
			}
		}
	}

	// AND マスク (ボトムアップ、1bpp、32px=4bytes/row)。バッジ外=1。
	mask := out[62+pixelBytes:]
	for row := 0; row < iconSize; row++ {
		y := iconSize - 1 - row
		for x := 0; x < iconSize; x++ {
			if !insideBadge(x, y) {
				byteIdx := x / 8
				bit := uint(7 - (x % 8))
				mask[row*4+byteIdx] |= 1 << bit
			}
		}
	}
	return out
}
