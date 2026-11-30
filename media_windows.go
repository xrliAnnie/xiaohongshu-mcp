//go:build windows

package main

import (
	"os"

	"github.com/pkg/errors"
)

// Windows 上不支持交接目录（本服务只在 macOS 上部署）；只保证能编译。
var errInboxUnsupported = errors.New("the media inbox is not supported on Windows")

func openInbox(string) (int, error) { return -1, errInboxUnsupported }

func openInboxFile(int, string) (*os.File, error) { return nil, errInboxUnsupported }
