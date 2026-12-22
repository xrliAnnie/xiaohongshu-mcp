package xiaohongshu

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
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

// 渲染进程崩溃引起的取消不算调用方取消：已读到的真实笔记照常返回，调用方自己取消仍然什么都不给。
func TestPaginationAfterRendererCrashKeepsCollectedNotes(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "<!doctype html><title>fixture</title>")
	})
	crashed, crash := context.WithCancelCause(context.Background())
	crash(ErrRendererCrashed)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	note := func(id string) Feed { return Feed{ID: id, NoteCard: NoteCard{Type: "normal"}} }
	notes := []Feed{note("a"), note("b"), note("c")}

	feeds, err := scrollAndCollectFeeds(crashed, page.Context(crashed), notes, 2) // 已经收齐
	require.NoError(t, err)
	require.Equal(t, notes[:2], feeds)

	feeds, err = scrollAndCollectFeeds(crashed, page.Context(crashed), notes[:1], 2) // 还差一些
	require.NoError(t, err)
	require.Equal(t, notes[:1], feeds)

	feeds, err = scrollAndCollectFeeds(crashed, page.Context(crashed), []Feed{{ID: "related-query"}}, 2)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, feeds)

	feeds, err = scrollAndCollectFeeds(canceled, page.Context(canceled), notes, 2)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, feeds)
}

// crashAfterRead 让崩溃紧跟在一次取消状态读取之后：同一次判断里再读一遍会得到不同答案。
type crashAfterRead struct {
	context.Context
	crash context.CancelCauseFunc
	armed func() bool
}

func (c crashAfterRead) Err() error {
	err := c.Context.Err()
	if c.armed() {
		c.crash(ErrRendererCrashed)
	}
	return err
}

func TestPaginationCrashDuringFinalCheckStaysWithinLimit(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "<!doctype html><title>fixture</title>")
	})
	ctx, crash := context.WithCancelCause(context.Background())
	defer crash(nil)
	note := func(id string) Feed { return Feed{ID: id, NoteCard: NoteCard{Type: "normal"}} }
	notes := []Feed{note("a"), note("b"), note("c")}

	feeds, err := scrollAndCollectFeeds(crashAfterRead{ctx, crash, func() bool { return true }}, page, notes, 2)
	require.NoError(t, err)
	require.Equal(t, notes[:2], feeds)
	require.ErrorIs(t, context.Cause(ctx), ErrRendererCrashed) // 崩溃确实落在这次判断里
}

func TestSearchCrashDuringFinalCheckKeepsReadNotes(t *testing.T) {
	var reading atomic.Bool
	page := navigationFixturePage(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reading" {
			reading.Store(true)
			return
		}
		// 读结果时页面发一个同步请求，之后的第一次取消状态读取就是末尾检查。
		fmt.Fprint(w, `<!doctype html><script>
const feeds = [{id: 'fixture-note', noteCard: {type: 'normal'}}];
feeds.toJSON = () => { const x = new XMLHttpRequest(); x.open('GET', '/reading', false); x.send(); return Array.from(feeds); };
window.__INITIAL_STATE__ = {search: {state: {value: 'success'}, feeds: {value: feeds}}};
</script>`)
	})
	ctx, crash := context.WithCancelCause(context.Background())
	defer crash(nil)

	feeds, err := NewSearchAction(page).Search(crashAfterRead{ctx, crash, reading.Load}, "fixture", 1)
	require.NoError(t, err)
	require.Len(t, feeds, 1)
	require.ErrorIs(t, context.Cause(ctx), ErrRendererCrashed)
}
