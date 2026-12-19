package browser

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/stretchr/testify/require"
)

type closingCDP struct {
	called chan struct{}
	err    error
}

func (c closingCDP) Call(ctx context.Context, _, method string, _ any) ([]byte, error) {
	if method != (proto.BrowserClose{}).ProtoReq() {
		return nil, errors.New("unexpected CDP command")
	}
	close(c.called)
	if c.err != nil {
		return nil, c.err
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c closingCDP) Event() <-chan *cdp.Event { return nil }

func TestSearchBrowserCloseJoinsOwnedExit(t *testing.T) {
	for _, stuck := range []bool{true, false} {
		name := "close error"
		if stuck {
			name = "close waits for deadline"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := closingCDP{called: make(chan struct{})}
			if !stuck {
				client.err = errors.New("fixture close failure")
			}
			interrupted := make(chan struct{})
			watchDone := make(chan struct{})
			close(watchDone)
			var stop sync.Once
			owner := &SearchBrowser{
				browser: rod.New().Client(client), profile: t.TempDir(),
				exited: make(chan struct{}), watchDone: watchDone,
				cancel: func() { stop.Do(func() { close(interrupted) }) },
			}
			done := make(chan error, 1)
			go func() { done <- owner.Close(ctx, func() {}) }()
			select {
			case <-client.called:
			case <-time.After(5 * time.Second):
				t.Fatal("close did not reach browser")
			}
			if stuck {
				cancel()
			}
			select {
			case <-interrupted:
			case <-time.After(5 * time.Second):
				t.Fatal("owned process was not interrupted")
			}
			select {
			case err := <-done:
				t.Fatalf("returned before process exit: %v", err)
			default:
			}
			close(owner.exited)
			select {
			case err := <-done:
				if stuck {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, client.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("did not release after process exit")
			}
			require.NoDirExists(t, owner.profile)
		})
	}
}
