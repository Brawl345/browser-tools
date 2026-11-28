package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"time"

	"browser-tools/browser"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/chromedp"
)

// MustSession connects to the browser, starting it when it is not running.
func MustSession(ctx context.Context, variant string, port int) *browser.Session {
	s, err := browser.Open(ctx, variant, port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if channel, ok := browser.CfTChannel(variant); ok {
		browser.CfTUpkeep(channel)
	}
	return s
}

// MustTab returns the current tab, already attached.
func MustTab(s *browser.Session) context.Context {
	tabCtx, err := s.ActiveTab()
	if err != nil || tabCtx == nil {
		fmt.Fprintf(os.Stderr, "error: no usable browser tab: %v\n", err)
		os.Exit(1)
	}
	if err := RunBounded(tabCtx); err != nil {
		fail("%v", err)
	}
	return tabCtx
}

// ErrTabStalled is returned when a tab does not answer in time, for example
// while a script keeps it busy or a dialog is open.
var ErrTabStalled = errors.New("the tab stopped answering")

var ErrTabClosed = errors.New("the tab was closed")

// tabPatience bounds a single round trip to a tab.
const tabPatience = 3 * time.Second

// explainTabError turns the errors a tab round trip ends with into what
// happened to the tab.
func explainTabError(err error) string {
	switch {
	case errors.Is(err, ErrTabClosed):
		return "the tab was closed"
	case errors.Is(err, ErrTabStalled):
		return "the tab stopped answering: a script or a dialog is keeping it busy"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "the connection to the tab was lost: it crashed or was closed"
	default:
		return err.Error()
	}
}

// RunBounded runs actions against a tab and gives up when the tab goes away.
func RunBounded(tabCtx context.Context, actions ...chromedp.Action[chromedp.Void]) error {
	return runWithin(tabCtx, tabPatience, actions...)
}

// runWithin is RunBounded with a tighter bound, for calls that must not run
// past a deadline.
func runWithin(tabCtx context.Context, d time.Duration, actions ...chromedp.Action[chromedp.Void]) error {
	d = min(d, tabPatience)
	if d <= 0 {
		return ErrTabStalled
	}
	_, err := browser.RunWithin(tabCtx, d, chromedp.Steps(actions...))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, chromedp.ErrTargetDetached), tabDetached(tabCtx):
		return ErrTabClosed
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, browser.ErrStillAttaching):
		return ErrTabStalled
	}
	return err
}

func tabDetached(tabCtx context.Context) bool {
	ch, err := chromedp.Detached(tabCtx)
	if err != nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// OnHit evaluates a JS function body with `el` bound to the element the last
// Locate call resolved, and decodes its return value into out.
func OnHit(tabCtx context.Context, body string, out any) error {
	script := fmt.Sprintf(`(function(el){ if (!el) return null; %s })(window.__btHit)`, body)
	var raw []byte
	if err := RunBounded(tabCtx, evalInto(script, &raw)); err != nil {
		return err
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func command[P, R any](cmd cdp.Command[P, R], params P) chromedp.Action[R] {
	return func(ctx context.Context, t *chromedp.Target) (R, error) {
		return cdp.Call(ctx, t, cmd, params)
	}
}

func call[P, R any](cmd cdp.Command[P, R], params P) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, cmd, params)
		return err
	})
}

func into[T any](a chromedp.Action[T], out *T) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		v, err := a(ctx, t)
		if err == nil {
			*out = v
		}
		return err
	})
}

// Unlike chromedp.Evaluate, a null result leaves out unchanged instead of failing with ErrJSNull.
func evalInto(js string, out any, opts ...chromedp.EvaluateOption) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		if out == nil {
			_, err := chromedp.Evaluate[chromedp.Void](js, opts...)(ctx, t)
			return err
		}
		raw, err := chromedp.Evaluate[[]byte](js, opts...)(ctx, t)
		if err != nil {
			return err
		}
		if p, ok := out.(*[]byte); ok {
			*p = raw
			return nil
		}
		if len(raw) == 0 {
			switch reflect.TypeOf(out).Elem().Kind() {
			case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
				raw = []byte("null")
			default:
				return chromedp.ErrJSUndefined
			}
		}
		return json.Unmarshal(raw, out)
	})
}

// PointerAt dispatches real mouse events at a viewport position. On a page
// with touch emulation (`resize --mobile`) a left click is sent as a tap.
func PointerAt(tabCtx context.Context, x, y float64, button input.MouseButton, clicks int64) error {
	if clicks > 0 && button == input.MouseButtonLeft {
		var touch bool
		if err := RunBounded(tabCtx, evalInto(`navigator.maxTouchPoints > 0`, &touch)); err != nil {
			return err
		}
		if touch {
			return TapAt(tabCtx, x, y, clicks)
		}
	}
	return RunBounded(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		if _, err := cdp.Call(ctx, t, input.DispatchMouseEvent, input.DispatchMouseEventParams{Type: input.DispatchMouseEventTypeMouseMoved, X: x, Y: y}); err != nil {
			return err
		}
		for i := int64(1); i <= clicks; i++ {
			if _, err := cdp.Call(ctx, t, input.DispatchMouseEvent, input.DispatchMouseEventParams{
				Type: input.DispatchMouseEventTypeMousePressed, X: x, Y: y, Button: button, Buttons: 1, ClickCount: i,
			}); err != nil {
				return err
			}
			if _, err := cdp.Call(ctx, t, input.DispatchMouseEvent, input.DispatchMouseEventParams{
				Type: input.DispatchMouseEventTypeMouseReleased, X: x, Y: y, Button: button, ClickCount: i,
			}); err != nil {
				return err
			}
		}
		return nil
	}))
}

// TapAt dispatches touch taps at a viewport position.
func TapAt(tabCtx context.Context, x, y float64, taps int64) error {
	return RunBounded(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		point := []*input.TouchPoint{{X: x, Y: y, RadiusX: new(4.0), RadiusY: new(4.0), Force: new(1.0)}}
		for range taps {
			if _, err := cdp.Call(ctx, t, input.DispatchTouchEvent, input.DispatchTouchEventParams{Type: input.DispatchTouchEventTypeTouchStart, TouchPoints: point}); err != nil {
				return err
			}
			if _, err := cdp.Call(ctx, t, input.DispatchTouchEvent, input.DispatchTouchEventParams{Type: input.DispatchTouchEventTypeTouchEnd, TouchPoints: []*input.TouchPoint{}}); err != nil {
				return err
			}
		}
		return nil
	}))
}

// Focus puts the keyboard focus on the element the last Locate call resolved.
func Focus(tabCtx context.Context) error {
	return OnHit(tabCtx, `el.focus({preventScroll: true}); return true;`, nil)
}

func fail(format string, a ...any) {
	for i, v := range a {
		if err, ok := v.(error); ok {
			a[i] = explainTabError(err)
		}
	}
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", a...)
	os.Exit(1)
}
