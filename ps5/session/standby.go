// Ported from chiaki-ng lib/src/session.c and lib/src/ctrl.c (AGPL-3.0). The ctrl-only flow follows playactor
// (src/remoteplay/session.ts, by its description; no code taken).

package session

import (
	"context"
	"fmt"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
)

// standbyWait bounds how long Standby waits for the console to close ctrl after GOTO_BED; a PS5 is in rest mode
// some 5 to 7 seconds after it.
const standbyWait = 10 * time.Second

// Standby puts the PS5 at addr to rest mode over the ctrl channel alone, without a stream: session init, ctrl,
// GOTO_BED at once (no payload), heartbeats answered, until the console closes ctrl or standbyWait passes. playactor
// puts a PS5 to rest this way; chiaki-ng sends the same GOTO_BED from a running session, which Session.Standby does.
// It returns nil once GOTO_BED went out. Its errors are those of Open.
func Standby(ctx context.Context, addr string, creds ps5.Credentials, opts Options) error {
	o, err := newOpener(addr, creds, opts)
	if err != nil {
		return err
	}
	o.log.DebugContext(ctx, "session: standby over ctrl alone", "addr", addr)
	nonce, ip, err := o.requestSession(ctx)
	if err != nil {
		return err
	}
	cipher, err := rpcrypt.NewAuthCipher(rpcrypt.PS5, nonce, o.morning)
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if err := sleep(ctx, ctrlStartDelay); err != nil {
		return err
	}
	c, rest, _, err := o.startCtrl(ctx, ip, cipher)
	if err != nil {
		return err
	}
	defer c.close()
	// Everything but heartbeats is read and let go: the receive loop keeps the remote counter right.
	c.onMessage = func(typ uint16, _ []byte) error {
		if typ == msgHeartbeatReq {
			if err := c.send(msgHeartbeatRep, nil); err != nil {
				o.log.Debug("ctrl: heartbeat reply failed", "err", err)
			}
		}
		return nil
	}
	c.start(rest)
	if err := c.send(msgGotoBed, nil); err != nil {
		return userError(err, "The PS5 at %s closed the Remote Play connection before it could be put to rest mode: "+
			"try again.", addr)
	}
	o.log.DebugContext(ctx, "session: GOTO_BED sent")
	t := time.NewTimer(standbyWait)
	defer t.Stop()
	select {
	case <-c.done:
		o.log.DebugContext(ctx, "session: the console closed ctrl after GOTO_BED")
	case <-t.C:
		o.log.DebugContext(ctx, "session: the console kept ctrl open after GOTO_BED", "waited", standbyWait)
	case <-ctx.Done():
	}
	return nil
}
