package xiaohongshu

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSearchDoesNotReturnPartialFeedsAfterCallerCancels(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	page := navigationFixturePage(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/scrolled" {
			cancel()
			return
		}
		fmt.Fprint(w, `<!doctype html><script>
window.__INITIAL_STATE__={search:{state:'success',feeds:{value:[{id:'fixture-note',noteCard:{type:'normal'}}]}}};
window.scrollBy=()=>{fetch('/scrolled')};
</script>`)
	})
	feeds, err := NewSearchAction(page).Search(ctx, "fixture", 200)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, feeds)
}

func TestPaginationKeepsRealNotesAtInnerDeadline(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "<!doctype html><title>fixture</title>")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inner := page.Context(ctx).Timeout(40 * time.Millisecond)
	defer inner.CancelTimeout()
	initial := []Feed{{ID: "note", NoteCard: NoteCard{Type: "normal"}}}
	feeds, err := scrollAndCollectFeeds(ctx, inner, initial, 200)
	require.NoError(t, err)
	require.Equal(t, initial, feeds)
	require.NoError(t, ctx.Err())

	inner = page.Context(ctx).Timeout(40 * time.Millisecond)
	defer inner.CancelTimeout()
	feeds, err = scrollAndCollectFeeds(ctx, inner, []Feed{{ID: "related-query"}}, 200)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, feeds)
}
