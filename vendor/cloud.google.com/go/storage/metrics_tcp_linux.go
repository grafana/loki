// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

package storage

import (
	"net"
	"syscall"
	"time"
)

// linuxTCPUserTimeout is the Linux TCP_USER_TIMEOUT socket option.
const linuxTCPUserTimeout = 0x12

// setTCPUserTimeout sets Linux TCP_USER_TIMEOUT on conn when it is a
// *net.TCPConn and timeout > 0. This mirrors grpc-go's internal
// SetTCPUserTimeout before conn is wrapped in countingConn.
func setTCPUserTimeout(conn net.Conn, timeout time.Duration) error {
	if timeout <= 0 {
		return nil
	}
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	rawConn, err := tcpConn.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	if err := rawConn.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, linuxTCPUserTimeout, int(timeout.Milliseconds()))
	}); err != nil {
		return err
	}
	return sockErr
}
