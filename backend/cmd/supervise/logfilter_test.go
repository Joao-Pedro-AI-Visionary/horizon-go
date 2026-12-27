package main

import (
	"bytes"
	"testing"
)

func TestProbeFilter(t *testing.T) {
	var out bytes.Buffer
	f := &probeFilter{out: &out}
	for _, s := range []string{
		"[12] [INF] Server is ready\n[12] [ERR] 127.0.0.1:1 - cid:8 - Client parser ERROR, state=18, i=1: proto='\"EAD / HTT",
		"P/1.1\\r\\nHost: horizon\"...'\n[12] [ERR] real ", "problem\n[12] [ERR] Client parser ERROR, state=3: proto='PUBB'\n",
	} {
		if n, err := f.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	want := "[12] [INF] Server is ready\n[12] [ERR] real problem\n[12] [ERR] Client parser ERROR, state=3: proto='PUBB'\n"
	if out.String() != want {
		t.Errorf("got %q", out.String())
	}
}
