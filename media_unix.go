//go:build !windows

package main

import (
	"os"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// openInbox 打开交接目录（不跟随链接），句柄在服务运行期间一直拿着。
func openInbox(path string) (int, error) {
	return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// openInboxFile 只打开交接目录里的一个普通文件。
// O_NOFOLLOW 拒绝符号链接；O_NONBLOCK 让 FIFO 也立即返回。
func openInboxFile(inboxFD int, name string) (*os.File, error) {
	fd, err := unix.Openat(inboxFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.Wrap(err, "打不开（不能是链接）")
	}
	file := os.NewFile(uintptr(fd), name)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = file.Close()
		return nil, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = file.Close()
		return nil, errors.New("不是普通文件")
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
