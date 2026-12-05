// Ported from chiaki-ng lib/src/session.c and lib/src/ctrl.c (AGPL-3.0): the requests are those of Open; the flow
// after them is playactor's ctrl-only standby.

package session

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStandbyOverCtrl(t *testing.T) {
	f := newFakePS5(t)
	d := &fakeDialer{}
	opts := f.options(d)
	done := make(chan error, 1)
	begin := time.Now()
	go func() { done <- Standby(t.Context(), "127.0.0.1", testCreds, opts) }()
	c := f.ctrl(t)
	// GOTO_BED goes out at once, without a payload and before any session ID.
	c.expect(t, msgGotoBed, nil)
	// Heartbeats are answered while the console gets ready to sleep; other messages are read and let go.
	c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
	c.write(t, 0x8050, []byte{1, 2, 3})
	c.sync(t)
	_ = c.conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Standby did not return when the console closed ctrl")
	}
	if time.Since(begin) >= standbyWait {
		t.Error("Standby waited out its limit although the console closed ctrl")
	}
	inits, ctrls, cipher := f.requests()
	if len(inits) != 1 || len(ctrls) != 1 {
		t.Fatalf("%d session init and %d ctrl requests", len(inits), len(ctrls))
	}
	checkCtrlRequest(t, ctrls[0], f.port, cipher)
	d.mu.Lock()
	streams := len(d.streams)
	d.mu.Unlock()
	if streams != 0 {
		t.Error("Standby started a stream")
	}
}

func TestStandbyOverCtrlEnds(t *testing.T) {
	t.Run("ctx", func(t *testing.T) {
		// A console that keeps ctrl open: Standby closes it when ctx ends, with GOTO_BED sent.
		f := newFakePS5(t)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- Standby(ctx, "127.0.0.1", testCreds, f.options(&fakeDialer{})) }()
		c := f.ctrl(t)
		c.expect(t, msgGotoBed, nil)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		c.waitClosed(t)
	})

	t.Run("busy", func(t *testing.T) {
		f := newFakePS5(t)
		f.set(func(f *fakePS5) { f.initAnswer = "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b10\r\n\r\n" })
		err := Standby(t.Context(), "127.0.0.1", testCreds, f.options(&fakeDialer{}))
		if !errors.Is(err, ErrBusy) {
			t.Errorf("Standby: %v", err)
		}
		wantUserError(t, err, "in use by another device")
	})

	t.Run("refused", func(t *testing.T) {
		f := newFakePS5(t)
		port := f.port
		_ = f.ln.Close()
		opts := f.options(&fakeDialer{})
		opts.Port = port
		err := Standby(t.Context(), "127.0.0.1", testCreds, opts)
		if !errors.Is(err, ErrRefused) {
			t.Errorf("Standby: %v", err)
		}
	})

	t.Run("bad registration", func(t *testing.T) {
		creds := testCreds
		creds.RPKey = nil
		err := Standby(t.Context(), "192.0.2.10", creds, Options{})
		wantUserError(t, err, "no valid RP-Key")
	})
}
