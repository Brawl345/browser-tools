package browser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto"
	cdpbrowser "github.com/chromedp/cdproto/browser"
	cdp "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

// TargetID re-exports the cdproto target.ID type for use in cmd package.
type TargetID = target.ID

func IsRunning(port int) bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == 200
}

// Launch starts the browser; extra is appended to its command line.
func Launch(variant string, port int, extra ...string) error {
	channel, isCfT := CfTChannel(variant)
	if isCfT {
		if v, err := ApplyStagedCfT(channel); err != nil {
			fmt.Fprintf(os.Stderr, "could not install the downloaded Chrome for Testing update: %v\n", err)
		} else if v != "" {
			fmt.Fprintf(os.Stderr, "Updated Chrome for Testing to %s\n", v)
		}
	}
	cfg, ok := GetConfig(variant)
	if !ok {
		return fmt.Errorf("unknown browser variant: %s", variant)
	}
	if _, err := os.Stat(cfg.Executable); err != nil {
		return fmt.Errorf("%s not found at %s – is it installed?", cfg.ProcessName, cfg.Executable)
	}

	udd := UserDataDir(variant)
	if err := os.MkdirAll(udd, 0o755); err != nil {
		return fmt.Errorf("failed to create user data dir: %w", err)
	}

	args := []string{
		fmt.Sprintf("--remote-debugging-port=%d", port),
		fmt.Sprintf("--user-data-dir=%s", udd),
		"--no-first-run",
		"--no-default-browser-check",
		// A window covered by another app stops rendering on macOS even while its
		// tabs report visible, and CDP input waits for a frame that never comes.
		"--disable-frame-rate-limit",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-background-timer-throttling",
	}
	if IsChromeForTesting(variant) {
		args = append(args, "--enable-unsafe-extension-debugging")
		if runtime.GOOS == "darwin" {
			// CfT is ad-hoc signed, so the keychain forgets "Always Allow" with every update.
			args = append(args, "--use-mock-keychain")
		}
	}
	if runtime.GOOS == "darwin" {
		// Chrome activates itself when it opens its startup window, but not for a
		// window opened over CDP.
		args = append(args, "--no-startup-window")
	} else {
		// Without it Chrome quits with its last window, as macOS Chrome does not.
		args = append(args, "--keep-alive-for-test")
	}
	args = append(args, extra...)

	c := exec.Command(cfg.Executable, args...)
	c.Stdout = nil
	c.Stderr = nil
	detachProcess(c)

	fmt.Fprintf(os.Stderr, "Starting %s on port %d...\n", cfg.ProcessName, port)
	if err := c.Start(); err != nil {
		return fmt.Errorf("failed to start browser: %w", err)
	}
	if err := waitUntilRunning(port, 15*time.Second); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		if err := openFirstWindow(port); err != nil {
			return err
		}
	}
	waitForExtensions(variant, port, extra)
	return nil
}

func waitUntilRunning(port int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		if IsRunning(port) {
			return nil
		}
	}
	return fmt.Errorf("browser did not become ready within %s", d)
}

func openFirstWindow(port int) error {
	brCtx, err := connect(context.Background(), port)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(brCtx, 5*time.Second)
	defer cancel()
	if _, err := chromedp.CallBrowser(ctx, target.CreateTarget, newWindowParams()); err != nil {
		return fmt.Errorf("cannot open a browser window: %w", err)
	}
	return nil
}

// Quit closes the browser listening on the port and returns once the port is
// free. Holders and the dialog keeper follow it on their own.
func Quit(port int) error {
	wsURL, err := browserWSURL(port)
	if err != nil {
		return err
	}
	ctx := context.Background()
	conn, err := remote.DialContext(ctx, wsURL)
	if err != nil {
		return err
	}
	// chromedp refuses Browser.close on its own executor, so it goes out raw.
	_ = conn.Write(ctx, &cdproto.Message{ID: 1, Method: cdproto.MethodType(cdpbrowser.CommandClose)})
	_ = conn.Close()
	_ = os.Remove(tabStateFile(port))
	deadline := time.Now().Add(8 * time.Second)
	for portInUse(port) {
		if time.Now().After(deadline) {
			return fmt.Errorf("the browser on port %d did not quit within 8s", port)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// newWindowRaise and activateRaiseWindow bound how long the browser may take
// to raise its window after opening a window or activating a tab.
const (
	newWindowRaise      = 1500 * time.Millisecond
	activateRaiseWindow = 500 * time.Millisecond
)

// EnsureRunning launches the browser only when nothing listens on the port. A
// browser that holds the port but is slow to answer (macOS App Nap throttles a
// background window) is waited for instead, because a second launch would
// open a new window on the same profile.
func EnsureRunning(variant string, port int) error {
	if IsRunning(port) {
		return nil
	}
	if !portInUse(port) {
		return Launch(variant, port)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if IsRunning(port) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("something listens on port %d but does not answer as a browser", port)
}

func portInUse(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func quietOpts() []chromedp.BrowserOption {
	return []chromedp.BrowserOption{
		chromedp.WithBrowserLogf(func(string, ...any) {}),
		chromedp.WithBrowserErrorf(func(string, ...any) {}),
	}
}

// Chrome focuses, and on macOS raises, a target created without focus=false.
func newTabParams() target.CreateTargetParams {
	return target.CreateTargetParams{URL: "about:blank", Focus: new(false)}
}

func newWindowParams() target.CreateTargetParams {
	p := newTabParams()
	p.NewWindow = new(true)
	return p
}

// ErrStillAttaching is returned when a tab did not finish attaching in time.
var ErrStillAttaching = errors.New("the tab is still attaching")

type attachKey struct{}

type attachment struct {
	done chan struct{}
	err  error
}

// AttachTab returns a context bound to an existing tab and starts attaching to
// it. The parent must already carry the browser connection, so every tab
// shares its websocket.
func AttachTab(brCtx context.Context, id TargetID, opts ...chromedp.ContextOption) context.Context {
	opts = append([]chromedp.ContextOption{chromedp.WithTargetID(id), chromedp.WithDetachOnCancel()}, opts...)
	ctx, _ := chromedp.NewContext(brCtx, opts...)
	a := &attachment{done: make(chan struct{})}
	// chromedp runs a target's read loop on the context of its first call, so
	// that call must carry no deadline or the tab stops answering for good.
	go func() {
		a.err = chromedp.Do(ctx)
		close(a.done)
	}()
	return context.WithValue(ctx, attachKey{}, a)
}

// RunWithin runs an action on a tab from AttachTab and ends it after d.
func RunWithin[T any](tabCtx context.Context, d time.Duration, action chromedp.Action[T]) (T, error) {
	var zero T
	deadline := time.Now().Add(d)
	if a, ok := tabCtx.Value(attachKey{}).(*attachment); ok {
		select {
		case <-a.done:
			if a.err != nil {
				return zero, a.err
			}
		case <-time.After(d):
			return zero, ErrStillAttaching
		}
	}
	ctx, cancel := context.WithDeadline(tabCtx, deadline)
	defer cancel()
	return chromedp.Run(ctx, action)
}

// TabInfo holds display information about a browser tab.
type TabInfo struct {
	ID    string
	Title string
	URL   string
}

// Session is a connection to a running browser. It owns a browser-level
// websocket that answers target queries without opening a throwaway tab, and
// caches one attached context per tab so repeated lookups stay cheap.
type Session struct {
	brCtx context.Context
	port  int
	mu    sync.Mutex
	tabs  map[TargetID]context.Context
}

// Open starts the browser if needed and connects to it.
func Open(ctx context.Context, variant string, port int) (*Session, error) {
	if err := EnsureRunning(variant, port); err != nil {
		return nil, err
	}
	if DialogAnswer != "" {
		EnsureDialogKeeper(variant, port)
		ReportKeptDialogs(port)
	}
	brCtx, err := connect(ctx, port)
	if err != nil {
		return nil, err
	}
	return &Session{brCtx: brCtx, port: port, tabs: map[TargetID]context.Context{}}, nil
}

// connect returns a context holding a browser-level connection.
func connect(ctx context.Context, port int) (context.Context, error) {
	// Cancellation is cut off here: the --timeout deadline reaching the tab
	// contexts would detach them while the command still reports its result.
	allocCtx, _ := remote.NewAllocator(context.WithoutCancel(ctx), fmt.Sprintf("http://127.0.0.1:%d", port))

	// A chromedp context normally creates its own tab on first use. Allocating
	// the browser by hand attaches to the websocket only, so target queries and
	// tab listings never disturb the user's window.
	brCtx, _ := chromedp.NewContext(allocCtx)
	c := chromedp.FromContext(brCtx)
	b, err := c.Allocator.Allocate(brCtx, quietOpts()...)
	if err != nil {
		return nil, fmt.Errorf("cannot talk to the browser on port %d: %w", port, err)
	}
	c.Browser = b
	return brCtx, nil
}

// Tab returns a cached context attached to the given tab.
func (s *Session) Tab(id TargetID) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx, ok := s.tabs[id]; ok {
		return ctx
	}
	var opts []chromedp.ContextOption
	if DialogAnswer != "" {
		opts = append(opts, dialogListener(func() context.Context { return s.Tab(id) }))
	}
	ctx := AttachTab(s.brCtx, id, opts...)
	s.tabs[id] = ctx
	return ctx
}

// Do runs browser-level CDP calls. The context it hands over carries the
// browser connection, so chromedp.CallBrowser reaches domains that live outside
// a tab (Target, Extensions, Browser) without opening one.
func (s *Session) Do(fn func(ctx context.Context) error) error {
	return fn(s.brCtx)
}

// ActiveTab returns a context for the current tab, opening one when the
// browser has no page tab at all.
func (s *Session) ActiveTab() (context.Context, error) {
	t, err := s.ActiveTarget()
	if err != nil {
		return nil, err
	}
	if t == nil {
		return s.NewTab()
	}
	return s.Tab(t.TargetID), nil
}

// NewTab opens a blank tab and attaches to it.
func (s *Session) NewTab() (context.Context, error) {
	res, err := chromedp.CallBrowser(s.brCtx, target.CreateTarget, newTabParams())
	if err != nil && strings.Contains(err.Error(), "no browser is open") {
		// On macOS Chrome keeps running without a window once its last tab
		// is closed, and only a new window can host a tab then.
		err = KeepFront(newWindowRaise, func() error {
			res, err = chromedp.CallBrowser(s.brCtx, target.CreateTarget, newWindowParams())
			return err
		})
	}
	if err != nil {
		return nil, err
	}
	id := res.TargetID
	s.MakeCurrent(id)
	return s.Tab(id), nil
}

// ActivateTabByID selects a tab by its target ID, leaving the frontmost app in
// front.
func (s *Session) ActivateTabByID(id string) error {
	err := s.activate(TargetID(id))
	if err == nil {
		s.MakeCurrent(TargetID(id))
	}
	return err
}

func (s *Session) activate(id TargetID) error {
	return KeepFront(activateRaiseWindow, func() error {
		_, err := chromedp.CallBrowser(s.brCtx, target.ActivateTarget, target.ActivateTargetParams{TargetID: id})
		return err
	})
}

// CloseTabByID closes a tab by its target ID.
func (s *Session) CloseTabByID(id string) error {
	_, err := chromedp.CallBrowser(s.brCtx, target.CloseTarget, target.CloseTargetParams{TargetID: target.ID(id)})
	return err
}

// StartNavigate fires a navigation without waiting for the page to fully load.
func StartNavigate(url string) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, page.Navigate, page.NavigateParams{URL: url})
		return err
	})
}

// ActivateCurrentTab brings the current tab and its window into focus.
func ActivateCurrentTab() chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := chromedp.CallBrowser(ctx, target.ActivateTarget, target.ActivateTargetParams{TargetID: t.TargetID})
		return err
	})
}

// SelectCurrentTab selects the current tab in its window, leaving the frontmost
// app in front.
func SelectCurrentTab() chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		return KeepFront(activateRaiseWindow, func() error {
			_, err := ActivateCurrentTab()(ctx, t)
			return err
		})
	})
}
