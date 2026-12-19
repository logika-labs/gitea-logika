// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package proxyprotocol

import (
	"fmt"
	"net"
	"os"
	"testing"

	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
)

func TestMain(m *testing.M) {
	os.Exit(func() int {
		shutdownLogika, err := test.StartLogika()
		if err != nil {
			fmt.Fprintf(os.Stderr, "unable to start logika: %v\n", err)
			return 1
		}
		defer shutdownLogika()
		return m.Run()
	}())
}

func TestReadProxyHeader(t *testing.T) {
	read := func(header string, acceptUnknown bool) (net.Addr, error) {
		client, server := net.Pipe()
		defer client.Close()
		go func() { _, _ = client.Write([]byte(header + "payload")) }()
		conn := NewConn(server, 0)
		conn.acceptUnknown = acceptUnknown
		defer conn.Close()
		err := conn.readProxyHeaderOnce()
		return conn.RemoteAddr(), err
	}

	addr, err := read("PROXY TCP4 192.0.2.1 192.0.2.2 1234 22\r\n", false)
	assert.NoError(t, err)
	assert.Equal(t, "192.0.2.1:1234", addr.String())

	_, err = read("PROXY UNKNOWN\r\n", false)
	assert.Error(t, err)

	_, err = read("PROXY UNKNOWN\r\n", true)
	assert.NoError(t, err)

	_, err = read("GET / HTTP/1.1\r\n\r\n", false)
	assert.Error(t, err)
}
