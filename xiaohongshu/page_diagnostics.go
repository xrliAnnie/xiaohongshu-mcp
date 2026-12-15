package xiaohongshu

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-rod/rod"
)

const filterProbeTimeout = 500 * time.Millisecond

type filterStoreSnapshot struct {
	Slot  *int
	State string
}

const filterStoreSnapshotJS = `(group) => {` + filterStoreJS + `
  const slot = Array.isArray(active) && Number.isSafeInteger(active[group]) ? active[group] : null;
  return {slot, state: ['loading', 'success', 'error'].includes(state) ? state : 'unknown'};
}`

func readFilterStoreSnapshot(page *rod.Page, group int) filterStoreSnapshot {
	value, err := page.Eval(filterStoreSnapshotJS, group)
	var snapshot filterStoreSnapshot
	if err != nil || value.Value.Unmarshal(&snapshot) != nil {
		return filterStoreSnapshot{State: "unknown"}
	}
	return snapshot
}

func collectionSortDiagnostics(page *rod.Page, pf pendingFilter, before filterStoreSnapshot) string {
	after := readFilterStoreSnapshot(page, pf.groupIdx)
	selection := "unknown"
	changed := "unknown"
	if after.Slot != nil {
		selection = "other"
		if *after.Slot == pf.optionIdx {
			selection = "expected"
		}
		if before.Slot != nil {
			changed = "no"
			if *before.Slot != *after.Slot {
				changed = "yes"
			}
		}
	}

	// 失败后按标签重新读取节点，旧节点可能已从 DOM 脱离。
	marker := "unknown"
	if option, err := findFilterOption(page, pf); err == nil {
		if value, err := option.Eval(`() => this.isConnected ? this.classList.contains('active') : null`); err == nil {
			switch value.Value.Val() {
			case true:
				marker = "active"
			case false:
				marker = "inactive"
			}
		}
	}
	return fmt.Sprintf("filter_selection=%s filter_selection_changed=%s filter_option_marker=%s filter_result_state=%s",
		selection, changed, marker, after.State)
}

type pageSnapshot struct {
	Host         string
	Path         string
	ReadyState   string
	InitialState bool
	SearchStore  bool
	SearchDOM    bool
	AppRoot      bool
	Mounted      bool
	LoginDialog  bool
	ErrorPage    bool
}

const pageSnapshotJS = `() => {
  const visible = (selector) => Array.from(document.querySelectorAll(selector))
    .some(el => el.getClientRects().length > 0 && getComputedStyle(el).visibility !== 'hidden');
  const app = document.querySelector('#app');
  return {
    host: location.hostname,
    path: location.pathname,
    readyState: document.readyState,
    initialState: window.__INITIAL_STATE__ !== undefined,
    searchStore: !!window.__INITIAL_STATE__?.search,
    searchDOM: location.pathname.replace(/\/$/, '') === '/search_result' &&
      !!document.querySelector('section.note-item, .search-result .note-item, [data-testid="search-result"]'),
    appRoot: !!app,
    mounted: !!app?.__vue_app__,
    loginDialog: visible('.login-container, .qr-login-container, [class*="login-modal"], [class*="login-dialog"]'),
    errorPage: visible('.error-wrapper, .not-found-wrapper, .blocked-wrapper')
  };
}`

func browserStepError(ctx context.Context, page *rod.Page, step string, err error) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", step, err)
	}

	// 操作的 deadline 已过，另给只读诊断留一个短窗口。
	probeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	value, probeErr := page.Context(probeContext).Eval(pageSnapshotJS)
	var snapshot pageSnapshot
	if probeErr == nil && value.Value.Unmarshal(&snapshot) == nil {
		return fmt.Errorf("%s: %w (%s)", step, context.DeadlineExceeded, snapshot)
	}
	return fmt.Errorf("%s: %w (final_url=unknown page_type=unknown ready_state=unknown initial_state=unknown search_dom=unknown)",
		step, context.DeadlineExceeded)
}

func (s pageSnapshot) String() string {
	host := strings.ToLower(s.Host)
	switch host {
	case "rednote.com", "www.rednote.com", "xiaohongshu.com", "www.xiaohongshu.com", "127.0.0.1", "localhost":
	default:
		host = "<other-host>"
	}
	path := strings.TrimRight(s.Path, "/")
	switch path {
	case "":
		path = "/"
	case "/explore", "/search_result", "/login", "/website-login", "/website-login/error", "/404":
	default:
		path = "/<other-path>"
	}
	ready := s.ReadyState
	switch ready {
	case "loading", "interactive", "complete":
	default:
		ready = "unknown"
	}
	kind := "other"
	switch {
	case path == "/website-login/error" || path == "/404" || s.ErrorPage:
		kind = "error"
	case path == "/login" || path == "/website-login" || s.LoginDialog:
		kind = "login"
	case path == "/search_result" && s.Mounted && !s.SearchStore:
		kind = "mounted_without_search_state"
	case ready == "complete" && s.AppRoot && !s.Mounted && !s.InitialState:
		kind = "unmounted_shell"
	}
	return fmt.Sprintf("final_url=%s%s page_type=%s ready_state=%s initial_state=%t search_dom=%t",
		host, path, kind, ready, s.InitialState, s.SearchDOM)
}
