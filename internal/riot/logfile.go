package riot

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// LogInfo は ShooterGame.log から抽出した情報です。
type LogInfo struct {
	Region        string
	Shard         string
	ClientVersion string
}

var (
	// 非貪欲・安全な GLZ ホスト抽出用パターン。
	glzHostRe = regexp.MustCompile(`https://glz-([a-zA-Z0-9-]+)-1\.([a-zA-Z0-9-]+)\.a\.pvp\.net`)
	// CI server version 抽出用パターン。
	ciVersionRe = regexp.MustCompile(`CI server version:\s*([A-Za-z0-9._-]+)`)
)

// DefaultLogFilePath は既定の ShooterGame.log パスを返します。
// %LOCALAPPDATA%\VALORANT\Saved\Logs\ShooterGame.log
func DefaultLogFilePath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			base = filepath.Join(home, "AppData", "Local")
		}
	}
	return filepath.Join(base, "VALORANT", "Saved", "Logs", "ShooterGame.log")
}

// ReadLogFile は path のログファイルを読み込みます。
func ReadLogFile(path string) (LogInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return LogInfo{}, fmt.Errorf("open log file: %w", err)
	}
	defer f.Close()
	return ParseLogReader(f)
}

// ParseLogReader はログを走査し、最後の一致行を採用します。
// ログには複数セッションが蓄積するため、各フィールドは最後にマッチした値で上書きされます。
// 1MB を超えるような非常に長い行でもエラーにならないよう bufio.Reader を使用します。
func ParseLogReader(r io.Reader) (LogInfo, error) {
	var info LogInfo
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			applyLogLine(line, &info)
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return info, fmt.Errorf("read log: %w", err)
		}
	}
	return info, nil
}

func applyLogLine(line string, info *LogInfo) {
	if m := glzHostRe.FindStringSubmatch(line); m != nil {
		info.Region = strings.ToLower(m[1])
		info.Shard = strings.ToLower(m[2])
	}
	if m := ciVersionRe.FindStringSubmatch(line); m != nil {
		info.ClientVersion = normalizeClientVersion(m[1])
	}
}

// normalizeClientVersion は "-shipping-" を含まないバージョンを
// "{0}-{1}-shipping-{2}-{3}" 形式に変換します。
// 例: release-13.11-12-6022148 -> release-13.11-shipping-12-6022148
func normalizeClientVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return v
	}
	if strings.Contains(v, "-shipping-") {
		return v
	}
	parts := strings.SplitN(v, "-", 4)
	if len(parts) == 4 {
		return fmt.Sprintf("%s-%s-shipping-%s-%s", parts[0], parts[1], parts[2], parts[3])
	}
	return v
}
