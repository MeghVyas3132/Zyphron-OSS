package testutil

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
)

// StartSMTP is a mail server that takes every email and hands its text on.
func StartSMTP(t *testing.T) (addr string, got <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // a test's listener
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	mails := make(chan string, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				say := func(s string) { _, _ = fmt.Fprint(c, s+"\r\n") }
				say("220 test")
				var body strings.Builder
				data := false
				for in := bufio.NewScanner(c); in.Scan(); {
					line := in.Text()
					switch {
					case data && line == ".":
						data = false
						mails <- body.String()
						body.Reset()
						say("250 ok")
					case data:
						body.WriteString(line + "\n")
					case line == "DATA":
						data = true
						say("354 go on")
					case line == "QUIT":
						say("221 bye")
						return
					default:
						say("250 ok")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), mails
}
