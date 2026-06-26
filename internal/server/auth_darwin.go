//go:build darwin

package server

import (
	"errors"
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func verifyConnUID(conn net.Conn) error {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("not a unix socket")
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return err
	}
	var credsErr error
	var uid uint32
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if err != nil {
			credsErr = err
			return
		}
		uid = cred.Uid
	})
	if err != nil {
		return err
	}
	if credsErr != nil {
		return credsErr
	}
	if uid != uint32(os.Getuid()) {
		return fmt.Errorf("unauthorized process uid: %d", uid)
	}
	return nil
}
