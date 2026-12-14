package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"browser-tools/browser"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/chromedp"
	flag "github.com/spf13/pflag"
)

func Mouse(ctx context.Context, variant string, port int, args []string) {
	fs := flag.NewFlagSet("mouse", flag.ExitOnError)
	to := fs.String("to", "", "target selector for drag")
	force := fs.Bool("force", false, "dispatch JS events even if the element is not visible")
	forceAvailable = true
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: browser-tools mouse <action> [--to <selector>] [--force] <selector>")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "Actions: click, dblclick, hover, right-click, drag")
		fmt.Fprintln(os.Stderr)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}
	if fs.NArg() < 2 {
		fs.Usage()
		os.Exit(1)
	}

	action, sel := fs.Arg(0), fs.Arg(1)
	if action == "drag" && *to == "" {
		fail("drag requires --to <selector>")
	}

	s := MustSession(ctx, variant, port)

	want := StateVisible
	if *force {
		want = StatePresent
	}
	m := Locate(ctx, s, sel, want)
	if !*force && action != "hover" {
		m = waitUncovered(ctx, s, sel, m)
	}
	settle := SettleAfter(m.Tab)

	var err error
	if *force {
		err = mouseForce(m.Tab, action, *to)
	} else {
		err = mouseNative(ctx, s, m, action, *to)
	}
	switch {
	case errors.Is(err, ErrTabClosed) && action != "drag":
		fmt.Printf("%s✓%s %s: %s%s (the tab closed itself)\n", ansiGreen, ansiReset, action, sel, pointerNote(m))
		return
	case err != nil:
		fail("%v", err)
	}

	settle()
	if tabDetached(m.Tab) {
		fmt.Printf("%s✓%s %s: %s%s (the tab closed itself)\n", ansiGreen, ansiReset, action, sel, pointerNote(m))
		return
	}
	fmt.Printf("%s✓%s %s: %s%s\n", ansiGreen, ansiReset, action, sel, pointerNote(m))
	if note := tabSwitchNote(s, m.Tab); note != "" {
		fmt.Println(note)
	}
}

// coverWait is how long a click waits for something on top of its target to
// go away, such as an overlay that fades out.
const coverWait = 2 * time.Second

// waitUncovered fails without clicking while another element lies on top of
// the target, because that element would get the click instead.
func waitUncovered(ctx context.Context, s *browser.Session, sel string, m *Match) *Match {
	deadline := time.Now().Add(coverWait)
	if d := budgetDeadline(ctx); d.Before(deadline) {
		deadline = d
	}
	for m.Covered != "" && time.Now().Before(deadline) {
		time.Sleep(pollInterval)
		next, err := TryLocate(ctx, s, sel, StateVisible)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		m = next
	}
	if m.Covered != "" {
		fail("%s lies on top of %s and would get the click\n  close or remove it first, or pass --force to click %s through JavaScript", m.Covered, sel, sel)
	}
	return m
}

// matchNote warns when a selector was ambiguous, so the caller knows the action
// hit the first of several elements.
func matchNote(m *Match) string {
	if m.Count > 1 {
		return " (first of " + fmt.Sprint(m.Count) + " matches)"
	}
	return ""
}

func pointerNote(m *Match) string {
	var parts []string
	if m.Count > 1 {
		parts = append(parts, fmt.Sprintf("first of %d matches", m.Count))
	}
	if m.Covered != "" {
		parts = append(parts, fmt.Sprintf("%s lies on top and gets the event", m.Covered))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

func mouseNative(ctx context.Context, s *browser.Session, m *Match, action, to string) error {
	switch action {
	case "click":
		return PointerAt(m.Tab, m.X, m.Y, input.MouseButtonLeft, 1)
	case "dblclick":
		return PointerAt(m.Tab, m.X, m.Y, input.MouseButtonLeft, 2)
	case "right-click":
		return PointerAt(m.Tab, m.X, m.Y, input.MouseButtonRight, 1)
	case "hover":
		return PointerAt(m.Tab, m.X, m.Y, input.MouseButtonNone, 0)
	case "drag":
		if err := OnHit(m.Tab, `window.__btDragSrc = el; return true;`, nil); err != nil {
			return err
		}
		dst := Locate(ctx, s, to, StateVisible)
		return drag(dst.Tab)
	default:
		return fmt.Errorf("unknown action %q (use: click, dblclick, hover, right-click, drag)", action)
	}
}

func mouseForce(tabCtx context.Context, action, to string) error {
	var body string
	switch action {
	case "click":
		body = `el.dispatchEvent(new MouseEvent('mousedown', {bubbles:true, cancelable:true, button:0}));
			el.dispatchEvent(new MouseEvent('mouseup',   {bubbles:true, cancelable:true, button:0}));
			el.click();
			return true;`
	case "dblclick":
		body = `el.dispatchEvent(new MouseEvent('dblclick', {bubbles:true, cancelable:true, button:0})); return true;`
	case "hover":
		body = `el.dispatchEvent(new MouseEvent('mouseover',  {bubbles:true}));
			el.dispatchEvent(new MouseEvent('mouseenter', {bubbles:false}));
			el.dispatchEvent(new MouseEvent('mousemove',  {bubbles:true}));
			return true;`
	case "right-click":
		body = `el.dispatchEvent(new MouseEvent('contextmenu', {bubbles:true, cancelable:true, button:2})); return true;`
	case "drag":
		body = fmt.Sprintf(`const dst = document.querySelector(%s);
			if (!dst) return false;
			const dt = new DataTransfer();
			el.dispatchEvent(new DragEvent('dragstart', {bubbles:true, cancelable:true, dataTransfer:dt}));
			dst.dispatchEvent(new DragEvent('dragenter', {bubbles:true, cancelable:true, dataTransfer:dt}));
			dst.dispatchEvent(new DragEvent('dragover',  {bubbles:true, cancelable:true, dataTransfer:dt}));
			dst.dispatchEvent(new DragEvent('drop',      {bubbles:true, cancelable:true, dataTransfer:dt}));
			el.dispatchEvent(new DragEvent('dragend',   {bubbles:true, cancelable:true, dataTransfer:dt}));
			return true;`, jsonStr(to))
	default:
		return fmt.Errorf("unknown action %q (use: click, dblclick, hover, right-click, drag)", action)
	}

	var ok bool
	if err := OnHit(tabCtx, body, &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the element did not accept the %s", action)
	}
	return nil
}

const dragHelpers = viewHelpers + `
	const into = (e, block) => e.scrollIntoView({ block, inline: block, behavior: "instant" });
	const both = (src, dst) => {
		const s = centre(src), d = centre(dst);
		return shown(src, s) && shown(dst, d) ? { sx: s.x, sy: s.y, dx: d.x, dy: d.y, fits: true } : null;
	};`

// Scrolling to the target moves the source, so both are measured after all scrolling.
const dragStartScript = dragHelpers + `
	const src = window.__btDragSrc;
	if (!src || !src.isConnected) return null;
	let fit = both(src, el);
	if (fit) return fit;
	into(src, "center");
	into(el, "nearest");
	fit = both(src, el);
	if (fit) return fit;
	into(src, "center");
	const c = centre(src);
	return { sx: c.x, sy: c.y, fits: false };`

const dragTargetScript = dragHelpers + `
	reveal(el);
	return centre(el);`

type dragStart struct {
	SX   float64 `json:"sx"`
	SY   float64 `json:"sy"`
	DX   float64 `json:"dx"`
	DY   float64 `json:"dy"`
	Fits bool    `json:"fits"`
}

func drag(tabCtx context.Context) error {
	var st *dragStart
	if err := OnHit(tabCtx, dragStartScript, &st); err != nil {
		return err
	}
	if st == nil {
		return errors.New("the drag source is gone or lies in another tab than the target")
	}

	press := mouseEvent(input.DispatchMouseEventTypeMousePressed, st.SX, st.SY)
	if st.Fits {
		return RunBounded(tabCtx, append(append([]chromedp.Action[chromedp.Void]{press}, dragMoves(st.SX, st.SY, st.DX, st.DY)...),
			mouseEvent(input.DispatchMouseEventTypeMouseReleased, st.DX, st.DY))...)
	}

	if err := RunBounded(tabCtx, press); err != nil {
		return err
	}
	var dst struct{ X, Y float64 }
	if err := OnHit(tabCtx, dragTargetScript, &dst); err != nil {
		_ = RunBounded(tabCtx, mouseEvent(input.DispatchMouseEventTypeMouseReleased, st.SX, st.SY))
		return err
	}
	return RunBounded(tabCtx, append(dragMoves(st.SX, st.SY, dst.X, dst.Y),
		mouseEvent(input.DispatchMouseEventTypeMouseReleased, dst.X, dst.Y))...)
}

func dragMoves(srcX, srcY, dstX, dstY float64) []chromedp.Action[chromedp.Void] {
	const steps = 10
	actions := make([]chromedp.Action[chromedp.Void], 0, steps)
	for i := 1; i <= steps; i++ {
		f := float64(i) / steps
		actions = append(actions, mouseEvent(input.DispatchMouseEventTypeMouseMoved, srcX+(dstX-srcX)*f, srcY+(dstY-srcY)*f))
	}
	return actions
}

func mouseEvent(typ input.DispatchMouseEventType, x, y float64) chromedp.Action[chromedp.Void] {
	p := input.DispatchMouseEventParams{Type: typ, X: x, Y: y, Button: input.MouseButtonLeft, Buttons: 1}
	if typ != input.DispatchMouseEventTypeMouseMoved {
		p.ClickCount = 1
	}
	if typ == input.DispatchMouseEventTypeMouseReleased {
		p.Buttons = 0
	}
	return call(input.DispatchMouseEvent, p)
}
