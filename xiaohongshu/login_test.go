package xiaohongshu

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/stretchr/testify/require"
)

func TestCheckLoginStatusWithSidebarBeforeWindowLoad(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow-image" {
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `<!doctype html><div class="main-container"><div class="user"><a class="link-wrapper"><span class="channel">Fixture</span></a></div></div><img src="/slow-image">`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	var loggedIn bool
	var err error
	require.NoError(t, rod.Try(func() {
		loggedIn, err = NewLogin(page).CheckLoginStatus(ctx)
	}))
	require.NoError(t, err)
	require.True(t, loggedIn)
	require.Equal(t, "interactive", page.MustEval(`() => document.readyState`).String())
}

func TestLoginTimeoutDoesNotExposePathIdentifiers(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/explore":
			http.Redirect(w, r, "/user/profile/fixture-user-id?token=fixture-secret", http.StatusFound)
		case "/slow-image":
			<-r.Context().Done()
		default:
			fmt.Fprint(w, `<!doctype html><div id="app">fixture-page-text</div><img src="/slow-image">`)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	loggedIn, err := NewLogin(page).CheckLoginStatus(ctx)
	require.False(t, loggedIn)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "final_url=127.0.0.1/<other-path>")
	require.ErrorContains(t, err, "ready_state=interactive")
	for _, private := range []string{"fixture-user-id", "fixture-secret", "fixture-page-text", "?token="} {
		require.NotContains(t, err.Error(), private)
	}
}
