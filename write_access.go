package main

import (
	"crypto/subtle"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/pkg/errors"
)

// defaultWriteTokenFile 是 -write-token-file 的默认值。取不到 home 目录时返回空（只读）。
func defaultWriteTokenFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "xiaohongshu-mcp", "write-token")
}

// loadWriteToken 读写操作凭据（FLY-6413）。path 为空或文件不存在是正常状态：只提供读工具。
// 凭据只从文件读：不进命令行参数，不写日志。
func loadWriteToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", errors.Wrap(err, "read write token file")
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("write token file is empty")
	}
	return token, nil
}

// carriesWriteToken 判断这个请求有没有带对写操作凭据。没配凭据时永远为 false。
func carriesWriteToken(req *http.Request, token string) bool {
	presented, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	return ok && token != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1
}
