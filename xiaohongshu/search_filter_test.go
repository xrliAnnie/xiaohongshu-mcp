package xiaohongshu

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
)

func TestCollectFilters(t *testing.T) {
	t.Run("默认值不点", func(t *testing.T) {
		pending, err := collectFilters([]FilterOption{{SortBy: "综合", NoteType: "不限", PublishTime: "不限"}})
		require.NoError(t, err)
		require.Empty(t, pending)
	})

	t.Run("按组顺序输出，同组以最后一个非空值为准", func(t *testing.T) {
		pending, err := collectFilters([]FilterOption{
			{PublishTime: "一天内", SortBy: "最新"},
			{SortBy: "最多收藏"},
			{SortBy: ""},
		})
		require.NoError(t, err)
		require.Equal(t, []pendingFilter{
			{group: "排序依据", option: "最多收藏", groupIdx: 0, optionIdx: 4},
			{group: "发布时间", option: "一天内", groupIdx: 2, optionIdx: 1},
		}, pending)
	})

	t.Run("全部五组", func(t *testing.T) {
		pending, err := collectFilters([]FilterOption{{
			SortBy: "最新", NoteType: "视频", PublishTime: "一周内", SearchScope: "已关注", Location: "同城",
		}})
		require.NoError(t, err)
		require.Len(t, pending, 5)
	})

	t.Run("写错的值在打开页面前就被拒绝，并列出可选值", func(t *testing.T) {
		_, err := collectFilters([]FilterOption{{NoteType: "不存在的类型"}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "笔记类型")
		require.Contains(t, err.Error(), "不存在的类型")
		require.Contains(t, err.Error(), "视频")
	})
}

// fakeFilterPanel 复刻 2026-11 实测的筛选面板：每个选项除真实节点（data-hp-bound）外，
// 还有一份几乎透明的诱饵节点（button-hp-installed、aria-hidden、opacity 1e-05、z-index -1），
// 二者在 DOM 里交错排列。诱饵被点中会记为 honeypot。
const fakeFilterPanel = `<!doctype html><html><body>
<div class="filter">筛选</div>
<div class="filter-panel"><div class="filter-container"><div class="filters-wrapper">
%s
</div></div></div>
<script>
window.__clicks = [];
document.addEventListener("click", (e) => {
  const tag = e.target.closest("div.tags");
  if (!tag) return;
  window.__clicks.push((tag.dataset.hpKind ? "honeypot:" : "real:") + tag.textContent.trim());
}, true);
</script></body></html>`

const (
	honeypotNode = `<div class="tags%s" button-hp-installed="1" data-hp-kind="filter-tag-%s" aria-hidden="true" tabindex="-1" style="position:absolute;opacity:1e-05;pointer-events:auto;z-index:-1;width:96px;height:40px;left:%dpx;top:0"><span>%s</span></div>`
	realNode     = `<div class="tags%s" data-hp-bound="1" style="display:inline-flex;width:96px;height:40px;margin-right:12px;"><span>%s</span></div>`
)

// fakeGroup 生成一组：label + 每个选项一份诱饵 + 一份真实节点。
// honeypotFirst 控制诱饵放在真实节点前还是后。skipDecoy 里的选项没有诱饵（真机上"不限"就是这样）。
func fakeGroup(label string, options []string, active string, honeypotFirst bool, skipDecoy ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<div class="filters"><span>%s</span><div class="tag-container" style="position:relative;">`, label)
	for i, opt := range options {
		cls := ""
		if opt == active {
			cls = " active"
		}
		decoy := fmt.Sprintf(honeypotNode, cls, opt, i*108, opt)
		for _, s := range skipDecoy {
			if s == opt {
				decoy = ""
			}
		}
		real := fmt.Sprintf(realNode, cls, opt)
		if honeypotFirst {
			b.WriteString(decoy + real)
		} else {
			b.WriteString(real + decoy)
		}
	}
	b.WriteString(`</div></div>`)
	return b.String()
}

func newFilterPanelServer(t *testing.T, honeypotFirst bool) *httptest.Server {
	t.Helper()
	groups := strings.Join([]string{
		fakeGroup("排序依据", []string{"综合", "最新", "最多点赞", "最多评论", "最多收藏"}, "综合", honeypotFirst),
		fakeGroup("笔记类型", []string{"不限", "视频", "图文"}, "不限", honeypotFirst, "不限"),
		fakeGroup("发布时间", []string{"不限", "一天内", "一周内", "半年内"}, "不限", honeypotFirst, "不限"),
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, fakeFilterPanel, groups)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFindFilterOptionSkipsHoneypot 回归：旧实现用 div.tags:nth-child(N) 定位，
// 面板里选项成对出现后下标错位，"最多收藏"会落到"最多点赞"的诱饵节点上，点不动一直等到 60s 超时。
func TestFindFilterOptionSkipsHoneypot(t *testing.T) {
	if os.Getenv("XHS_BROWSER_TESTS") == "" {
		t.Skip("set XHS_BROWSER_TESTS=1 to run local-fixture browser tests (headless Chrome)")
	}
	t.Setenv("COOKIES_PATH", filepath.Join(t.TempDir(), "cookies.json"))

	for _, honeypotFirst := range []bool{true, false} {
		name := "诱饵在后"
		if honeypotFirst {
			name = "诱饵在前"
		}
		t.Run(name, func(t *testing.T) {
			srv := newFilterPanelServer(t, honeypotFirst)
			b := browser.NewBrowser(true, browser.WithBinPath(isolatedFixtureChrome(t)))
			defer b.Close()
			page := b.NewPage()
			defer page.Close()
			page.MustNavigate(srv.URL).MustWaitLoad()

			for _, pf := range []pendingFilter{
				{group: "排序依据", option: "最多收藏"},
				{group: "发布时间", option: "一天内"},
				{group: "笔记类型", option: "图文"},
			} {
				opt, err := findFilterOption(page, pf)
				require.NoError(t, err, pf.option)
				require.NoError(t, opt.Click(proto.InputMouseButtonLeft, 1), pf.option)
			}

			clicks := page.MustEval(`() => window.__clicks.join(",")`).String()
			require.Equal(t, "real:最多收藏,real:一天内,real:图文", clicks)
		})
	}

	t.Run("找不到的组和选项给出明确错误", func(t *testing.T) {
		srv := newFilterPanelServer(t, true)
		b := browser.NewBrowser(true, browser.WithBinPath(isolatedFixtureChrome(t)))
		defer b.Close()
		page := b.NewPage()
		defer page.Close()
		page.MustNavigate(srv.URL).MustWaitLoad()

		_, err := findFilterOption(page, pendingFilter{group: "位置距离", option: "同城"})
		require.ErrorContains(t, err, "位置距离")

		_, err = findFilterOption(page, pendingFilter{group: "排序依据", option: "最火"})
		require.ErrorContains(t, err, "最火")
		require.ErrorContains(t, err, "最多收藏", "应列出页面上实际有的选项")
	})

	t.Run("前面有没有标签的无关组：跳过它，继续找目标组", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			unlabeled := `<div class="filters"><div class="tag-container"><div class="tags"><span>别的</span></div></div></div>`
			fmt.Fprintf(w, fakeFilterPanel, unlabeled+fakeGroup("排序依据", []string{"综合", "最新"}, "综合", true))
		}))
		defer srv.Close()
		b := browser.NewBrowser(true, browser.WithBinPath(isolatedFixtureChrome(t)))
		defer b.Close()
		page := b.NewPage()
		defer page.Close()
		page.MustNavigate(srv.URL).MustWaitLoad()

		opt, err := findFilterOption(page, pendingFilter{group: "排序依据", option: "最新"})
		require.NoError(t, err)
		require.Equal(t, "最新", strings.TrimSpace(opt.MustText()))
	})

	t.Run("display:none 的节点即使不透明度为 1 也不可见", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			hidden := `<div class="filters"><span>排序依据</span><div class="tag-container">` +
				`<div class="tags" style="display:none"><span>最新</span></div></div></div>`
			fmt.Fprintf(w, fakeFilterPanel, hidden)
		}))
		defer srv.Close()
		b := browser.NewBrowser(true, browser.WithBinPath(isolatedFixtureChrome(t)))
		defer b.Close()
		page := b.NewPage()
		defer page.Close()
		page.MustNavigate(srv.URL).MustWaitLoad()

		_, err := findFilterOption(page, pendingFilter{group: "排序依据", option: "最新"})
		require.ErrorContains(t, err, "不可见")
	})

	t.Run("只剩诱饵节点时报不可见，不点它", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			decoyOnly := `<div class="filters"><span>排序依据</span><div class="tag-container">` +
				fmt.Sprintf(honeypotNode, "", "最新", 0, "最新") + `</div></div>`
			fmt.Fprintf(w, fakeFilterPanel, decoyOnly)
		}))
		defer srv.Close()
		b := browser.NewBrowser(true, browser.WithBinPath(isolatedFixtureChrome(t)))
		defer b.Close()
		page := b.NewPage()
		defer page.Close()
		page.MustNavigate(srv.URL).MustWaitLoad()

		_, err := findFilterOption(page, pendingFilter{group: "排序依据", option: "最新"})
		require.ErrorContains(t, err, "不可见")
	})
}

// fakeSearchState 复刻页面自己记录的筛选状态：点击时 activeFilters 与 state 同时变化（loading 且 feeds 清空），
// 请求完成后 state 回到 success。mode：normal 正常完成；stuck 永远 loading；wrong 完成但选中了别的选项。
const fakeSearchState = `<!doctype html><html><body><script>
const mode = %q;
const search = {
  activeFilters: {_value: [0, 0, 0, 0, 0]},
  state: {value: "success"},
  feeds: {value: [{id: "a"}, {id: "b"}]},
};
window.__INITIAL_STATE__ = {search};
window.pick = (group, option) => {
  search.activeFilters._value[group] = mode === "wrong" ? (option + 1) %% 5 : option;
  search.state.value = "loading";
  search.feeds.value = [];
  if (mode === "stuck") return;
  setTimeout(() => { search.feeds.value = [{id: "c"}, {id: "d"}]; search.state.value = "success"; }, 600);
};
</script></body></html>`

func newSearchStatePage(t *testing.T, mode string) (*rod.Page, func()) {
	t.Helper()
	t.Setenv("COOKIES_PATH", filepath.Join(t.TempDir(), "cookies.json"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, fakeSearchState, mode)
	}))
	b := browser.NewBrowser(true, browser.WithBinPath(isolatedFixtureChrome(t)))
	page := b.NewPage()
	page.MustNavigate(srv.URL).MustWaitLoad()
	return page, func() {
		_ = page.Close()
		b.Close()
		srv.Close()
	}
}

func TestWaitFilterApplied(t *testing.T) {
	if os.Getenv("XHS_BROWSER_TESTS") == "" {
		t.Skip("set XHS_BROWSER_TESTS=1 to run local-fixture browser tests (headless Chrome)")
	}

	t.Run("等到该项已选中且结果加载完成，不在 loading 中途返回", func(t *testing.T) {
		page, cleanup := newSearchStatePage(t, "normal")
		defer cleanup()

		page.MustEval(`() => window.pick(2, 1)`)
		require.NoError(t, waitFilterApplied(page, 2, 1, 10*time.Second))
		require.Equal(t, "success", page.MustEval(`() => window.__INITIAL_STATE__.search.state.value`).String())
		require.Equal(t, 2, page.MustEval(`() => window.__INITIAL_STATE__.search.feeds.value.length`).Int())
	})

	t.Run("连点两项：只认本项，上一项选中的状态不算", func(t *testing.T) {
		page, cleanup := newSearchStatePage(t, "normal")
		defer cleanup()

		page.MustEval(`() => window.pick(0, 4)`)
		require.NoError(t, waitFilterApplied(page, 0, 4, 10*time.Second))
		// 第二组还没点：等第二组的第 1 项必须超时，而不是因为第一组已选中就通过
		require.Error(t, waitFilterApplied(page, 2, 1, 1*time.Second))
		page.MustEval(`() => window.pick(2, 1)`)
		require.NoError(t, waitFilterApplied(page, 2, 1, 10*time.Second))
	})

	t.Run("一直 loading：到上限报错，上限是硬的", func(t *testing.T) {
		page, cleanup := newSearchStatePage(t, "stuck")
		defer cleanup()

		page.MustEval(`() => window.pick(2, 1)`)
		start := time.Now()
		err := waitFilterApplied(page, 2, 1, 1*time.Second)
		require.Error(t, err)
		require.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("页面选中了别的选项：报错", func(t *testing.T) {
		page, cleanup := newSearchStatePage(t, "wrong")
		defer cleanup()

		page.MustEval(`() => window.pick(2, 1)`)
		require.Error(t, waitFilterApplied(page, 2, 1, 2*time.Second))
	})

	t.Run("页面里没有筛选状态：报错而不是当作成功", func(t *testing.T) {
		page, cleanup := newSearchStatePage(t, "normal")
		defer cleanup()

		page.MustEval(`() => { delete window.__INITIAL_STATE__.search.activeFilters; }`)
		require.Error(t, waitFilterApplied(page, 2, 1, 1*time.Second))
	})

	t.Run("页面读取一直失败：错误里带上最后一次浏览器读取错误", func(t *testing.T) {
		page, cleanup := newSearchStatePage(t, "stuck")
		defer cleanup()

		require.NoError(t, page.Close())
		err := waitFilterApplied(page, 2, 1, 2*time.Second)
		require.Error(t, err)
		require.Contains(t, err.Error(), "最后一次读取页面状态的错误")
	})

	t.Run("调用方取消后立刻返回", func(t *testing.T) {
		page, cleanup := newSearchStatePage(t, "stuck")
		defer cleanup()

		ctx, cancel := context.WithCancel(context.Background())
		cancelled := page.Context(ctx)
		time.AfterFunc(500*time.Millisecond, cancel)

		start := time.Now()
		require.Error(t, waitFilterApplied(cancelled, 2, 1, 30*time.Second))
		require.Less(t, time.Since(start), 5*time.Second)
	})
}

func TestCollectionSortTimeoutDescribesSelection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		click  string
		fields []string
	}{
		{
			name:   "click leaves the selection unchanged",
			fields: []string{"filter_selection=other", "filter_selection_changed=no", "filter_option_marker=inactive", "filter_result_state=success"},
		},
		{
			name:   "visible selection uses a different slot",
			click:  `search.activeFilters.value[0] = 3; this.classList.add('active');`,
			fields: []string{"filter_selection=other", "filter_selection_changed=yes", "filter_option_marker=active", "filter_result_state=success"},
		},
		{
			name:   "selected but still loading",
			click:  `search.activeFilters.value[0] = 4; this.classList.add('active'); search.state.value = 'loading';`,
			fields: []string{"filter_selection=expected", "filter_selection_changed=yes", "filter_option_marker=active", "filter_result_state=loading"},
		},
		{
			name:   "unexpected page state is represented by an enum",
			click:  `delete search.activeFilters; search.state.value = 'private-state-fixture';`,
			fields: []string{"filter_selection=unknown", "filter_selection_changed=unknown", "filter_option_marker=inactive", "filter_result_state=unknown"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				fmt.Fprintf(w, `<!doctype html><div class="filter">筛选</div>
<div class="filter-panel"><div class="filters"><span>排序依据</span>
<div class="tags" onclick="%s">最多收藏</div></div></div>
<script>
const search = {activeFilters: {value: [0]}, state: {value: 'success'}, feeds: {value: [{id: 'private-note-fixture'}]}};
window.__INITIAL_STATE__ = {search};
</script>`, tc.click)
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := NewSearchAction(page).Search(ctx, "private-keyword-fixture", 1, FilterOption{SortBy: "最多收藏"})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorContains(t, err, "等待筛选「最多收藏」生效")
			require.ErrorContains(t, err, "filter_probe=ok")
			for _, field := range tc.fields {
				require.ErrorContains(t, err, field)
			}
			for _, private := range []string{"private-keyword-fixture", "private-note-fixture", "private-state-fixture"} {
				require.NotContains(t, err.Error(), private)
			}
		})
	}
}

func TestCollectionSortWithPublishTime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       string
		failedStep string
		wantClicks string
	}{
		{name: "restrict the date before sorting", mode: "sort-first-stalls", wantClicks: "2,0"},
		{name: "reject results when sorting resets the date", mode: "sort-resets-date", failedStep: "最多收藏", wantClicks: "2,0"},
		{name: "diagnose the failed date before trying to sort", mode: "date-stalls", failedStep: "一天内", wantClicks: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				fmt.Fprintf(w, `<!doctype html><div class="filter">筛选</div>
<div class="filter-panel">
<div class="filters"><span>排序依据</span><div class="tags" onclick="pick(0, 4)">最多收藏</div></div>
<div class="filters"><span>发布时间</span><div class="tags" onclick="pick(2, 1)">一天内</div></div>
</div>
<script>
const mode = %q;
window.clicks = [];
const active = [0, 0, 0];
const search = {activeFilters: {value: active}, state: {value: 'success'}, feeds: {value: [{id: 'unfiltered'}]}};
window.__INITIAL_STATE__ = {search};
function pick(group, option) {
  clicks.push(group);
  if (group === 2 && (mode === 'date-stalls' || (mode === 'sort-first-stalls' && active[0] === 4))) {
    search.state.value = 'loading';
    return;
  }
  active[group] = option;
  if (mode === 'sort-resets-date' && group === 0) active[2] = 0;
  search.feeds.value = [{id: active[0] === 4 && active[2] === 1 ? 'both-filters' : 'one-filter'}];
}
</script>`, tc.mode)
			})
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			feeds, err := NewSearchAction(page).Search(ctx, "fixture", 1,
				FilterOption{SortBy: "最多收藏", PublishTime: "一天内"})
			if tc.failedStep != "" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorContains(t, err, "等待筛选「"+tc.failedStep+"」生效")
				require.ErrorContains(t, err, "filter_probe=ok")
				require.Empty(t, feeds)
			} else {
				require.NoError(t, err)
				require.Len(t, feeds, 1)
				require.Equal(t, "both-filters", feeds[0].ID)
			}
			require.Equal(t, tc.wantClicks, page.MustEval(`() => clicks.join(',')`).String())
		})
	}
}

func TestSearchMostCommentsAndWeekPreserveBothFilters(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<!doctype html><div class="filter">筛选</div>
<div class="filter-panel">
<div class="filters"><span>排序依据</span><div class="tags" onclick="pick(0,3)">最多评论</div></div>
<div class="filters"><span>发布时间</span><div class="tags" onclick="pick(2,2)">一周内</div></div>
</div>
<script>
const notes = (prefix) => Array.from({length:12}, (_,i) => ({id: prefix+'-'+i, noteCard:{type:'normal'}}));
const active = [0,0,0];
const search = {activeFilters:{value:active}, state:{value:'success'}, feeds:{value:notes('unfiltered')}};
window.__INITIAL_STATE__ = {search};
function pick(group, option) {
  active[group] = option;
  search.feeds.value = notes(active[0] === 3 && active[2] === 2 ? 'both' : 'one');
}
</script>`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keyword := "亚马逊卖家 算利润 亏钱"
	feeds, err := NewSearchAction(page).Search(ctx, keyword, 12, FilterOption{SortBy: "最多评论", PublishTime: "一周内"})
	require.NoError(t, err)
	require.Len(t, feeds, 12)
	require.Equal(t, "both-0", feeds[0].ID)
	require.True(t, IsSearchNote(feeds[0]))

	feeds, err = NewSearchAction(page).Search(ctx, keyword, 12)
	require.NoError(t, err)
	require.Len(t, feeds, 12)
	require.Equal(t, "unfiltered-0", feeds[0].ID)
}
