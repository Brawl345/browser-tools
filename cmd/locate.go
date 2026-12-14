package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"browser-tools/browser"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// Selector states a Locate call can wait for.
const (
	StateVisible = "visible"
	StatePresent = "present"
	StateHidden  = "hidden"
	StateAbsent  = "absent"
)

// pollInterval is how often the page is asked again while waiting.
const pollInterval = 120 * time.Millisecond

// lastLookGrace is the least time a poll gets, even right at the deadline. It
// may run past the deadline that way, which still lies before the watchdog.
const lastLookGrace = 300 * time.Millisecond

// retargetInterval is how often the active tab is looked up again during a
// wait, so a dialog opening in a new tab is picked up mid-wait.
const retargetInterval = 400 * time.Millisecond

// Match describes the element a selector resolved to.
type Match struct {
	Count   int     `json:"n"`
	Path    string  `json:"path"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Visible bool    `json:"visible"`
	Covered string  `json:"covered"`

	// Tab is the tab the element was found in.
	Tab context.Context `json:"-"`
}

var (
	chainPattern   = regexp.MustCompile(`\s>>>?\s`)
	cssTextPattern = regexp.MustCompile(`\S\s+text=`)
)

// SelectorKind classifies a selector string.
func SelectorKind(sel string) string {
	s := strings.TrimSpace(sel)
	switch {
	case chainPattern.MatchString(s):
		return "chain"
	case !strings.HasPrefix(s, "text=") && !strings.HasPrefix(s, "xpath=") && !strings.HasPrefix(s, "/") &&
		!strings.HasPrefix(s, "./") && !strings.HasPrefix(s, "(") && cssTextPattern.MatchString(s):
		return "chain"
	case strings.HasPrefix(s, "text="):
		return "text"
	case strings.HasPrefix(s, "xpath="), strings.HasPrefix(s, "/"), strings.HasPrefix(s, "./"),
		strings.HasPrefix(s, "../"), strings.HasPrefix(s, "(/"), strings.HasPrefix(s, "(./"):
		return "xpath"
	default:
		return "css"
	}
}

// Scrolling moves content under the resting mouse pointer, which closes hover
// menus, so reveal leaves an element alone while its centre is on screen.
const viewHelpers = `
	const centre = e => { const r = e.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; };
	const shown = (e, p) => {
		if (p.x < 0 || p.y < 0 || p.x >= innerWidth || p.y >= innerHeight) return false;
		for (let a = e.parentElement || e.getRootNode().host; a; a = a.parentElement || a.getRootNode().host) {
			const s = getComputedStyle(a);
			if (!/auto|scroll|hidden|clip/.test(s.overflowX + s.overflowY)) continue;
			const r = a.getBoundingClientRect();
			if (p.x < r.left || p.x > r.right || p.y < r.top || p.y > r.bottom) return false;
		}
		return true;
	};
	const reveal = e => {
		if (shown(e, centre(e))) return;
		e.scrollIntoView({ block: "nearest", inline: "nearest", behavior: "instant" });
		if (!shown(e, centre(e))) e.scrollIntoView({ block: "center", inline: "center", behavior: "instant" });
	};`

// findScript is the single in-page resolver behind every selector. It handles
// CSS, XPath and text= selectors, looks inside open shadow roots when the light
// DOM has no match, and parks the winner on window.__btHit so follow-up scripts
// can act on it without a second lookup.
const findScript = `(function(sel, kind, want){` + viewHelpers + `
	// Coerced, because properties such as title are an SVGTitleElement on SVG
	// nodes rather than a string.
	const norm = s => (s == null ? "" : String(s)).replace(/\s+/g, " ").trim();

	function shadowRoots(root) {
		const out = [];
		const walk = r => {
			for (const el of r.querySelectorAll("*")) {
				if (el.shadowRoot) { out.push(el.shadowRoot); walk(el.shadowRoot); }
			}
		};
		if (root.shadowRoot) { out.push(root.shadowRoot); walk(root.shadowRoot); }
		walk(root);
		return out;
	}

	function byCSS(s, root) {
		let hits = [];
		try { hits = [...root.querySelectorAll(s)]; }
		catch (e) { return { error: "invalid CSS selector: " + e.message }; }
		if (!hits.length) {
			for (const r of shadowRoots(root)) hits.push(...r.querySelectorAll(s));
		}
		return { hits };
	}

	function byXPath(s, root) {
		let r;
		try { r = document.evaluate(s, root, null, XPathResult.ORDERED_NODE_SNAPSHOT_TYPE, null); }
		catch (e) { return { error: "invalid XPath: " + e.message }; }
		const hits = [];
		let other = 0;
		for (let i = 0; i < r.snapshotLength; i++) {
			const n = r.snapshotItem(i);
			if (n && n.nodeType === 1) hits.push(n); else other++;
		}
		if (!hits.length && other) {
			return { error: "XPath matched " + other + " node(s) that are not elements; drop a trailing /text() or /@attr" };
		}
		return { hits };
	}

	const SKIP = { SCRIPT: 1, STYLE: 1, HEAD: 1, TITLE: 1, NOSCRIPT: 1, META: 1, LINK: 1, TEMPLATE: 1 };

	// Text of every element in one bottom-up pass, with script and style
	// contents left out so a wrapper does not inherit source code as its label.
	// Each entry is cut off at cap: an element carrying more text than that is
	// an article, not a label, and keeping whole page texts around would make
	// the pass cost time quadratic in the size of the document.
	function textMap(root, cap) {
		const m = new Map();
		const els = [...root.querySelectorAll("*")];
		for (let i = els.length - 1; i >= 0; i--) {
			const el = els[i];
			if (SKIP[el.tagName]) { m.set(el, ""); continue; }
			let s = "";
			for (const n of el.childNodes) {
				if (n.nodeType === 3) s += n.nodeValue;
				else if (n.nodeType === 1) s += (m.get(n) || "");
				if (s.length > cap) break;
			}
			m.set(el, s.slice(0, cap));
		}
		return m;
	}

	function labels(el, text) {
		const t = el.tagName;
		const out = [el.getAttribute("aria-label"), el.title];
		if (t === "INPUT" || t === "TEXTAREA" || t === "SELECT") {
			out.push(el.value, el.placeholder);
		} else if (t === "IMG") {
			out.push(el.alt);
		} else {
			out.push(text, el.getAttribute("value"));
		}
		return out.map(norm).filter(Boolean);
	}

	// labelCap is the longest text an element may carry and still count as a
	// label for it.
	function byText(needle, root) {
		const want = norm(needle).toLowerCase();
		const labelCap = Math.max(400, want.length * 2);
		const exact = [], loose = [];
		for (const r of [root, ...shadowRoots(root)]) {
			const texts = textMap(r, labelCap);
			for (const el of r.querySelectorAll("*")) {
				if (SKIP[el.tagName]) continue;
				const ls = labels(el, texts.get(el) || "");
				if (ls.some(l => l.toLowerCase() === want)) exact.push(el);
				else if (ls.some(l => l.toLowerCase().includes(want))) loose.push(el);
			}
		}
		let hits = exact.length ? exact : loose;
		// Keep the innermost carrier of the text, so a wrapper div does not win
		// over the button inside it.
		hits = hits.slice(0, 300);
		hits = hits.filter(el => !hits.some(o => o !== el && el.contains(o)));
		// A visible match always beats a hidden duplicate.
		hits.sort((a, b) => (visible(b) ? 1 : 0) - (visible(a) ? 1 : 0));
		return { hits };
	}

	// Visibility follows what a user can interact with: laid out, not hidden by
	// the box model. Opacity is left out because fade-in overlays are clickable
	// while they animate.
	function visible(el) {
		const r = el.getBoundingClientRect();
		const s = getComputedStyle(el);
		return r.width > 0 && r.height > 0 && s.visibility !== "hidden" && s.display !== "none";
	}

	function cssPath(el) {
		if (el.getRootNode() !== document) return "";
		const parts = [];
		while (el && el.nodeType === 1 && el !== document.documentElement) {
			const parent = el.parentElement;
			if (!parent) break;
			let i = 1;
			for (let s = el.previousElementSibling; s; s = s.previousElementSibling) {
				if (s.localName === el.localName) i++;
			}
			parts.unshift(CSS.escape(el.localName) + ":nth-of-type(" + i + ")");
			el = parent;
		}
		parts.unshift("html");
		return parts.join(" > ");
	}

	function kindOf(p) {
		return p.startsWith("text=") ? "text" : /^xpath=|^\(?\.?\.?\//.test(p) ? "xpath" : "css";
	}

	const PLAYWRIGHT = /:(has-text|text|text-is|visible)\(|:visible\b/;

	// "a >> b" and "a >>> b" look for b inside each match of a, shadow root
	// included; "css text=Label" is short for "css >> text=Label".
	function split(s) {
		const out = [];
		for (const chunk of s.split(/\s+>>>?\s+/)) {
			const c = chunk.trim();
			const m = c.match(/^(.*?\S)\s+(text=.*)$/s);
			if (m && kindOf(m[1]) === "css") out.push(m[1], m[2]); else out.push(c);
		}
		return out;
	}

	function resolve(parts) {
		let scopes = [document];
		for (const p of parts) {
			const k = kindOf(p);
			const found = new Set();
			for (const sc of scopes) {
				const r = k === "xpath" ? byXPath(p.replace(/^xpath=/, ""), sc) : k === "text" ? byText(p.slice(5), sc) : byCSS(p.replace(/^css=/, ""), sc);
				if (r.error && k === "css" && PLAYWRIGHT.test(p)) {
					return { error: "this is Playwright syntax, which browser-tools does not know. To find text inside an element, write \x60.box text=Label\x60" };
				}
				if (r.error) return r;
				for (const h of r.hits) found.add(h);
			}
			scopes = [...found];
			if (!scopes.length) break;
		}
		return { hits: scopes };
	}
	window.__btSplit = split;
	window.__btResolve = resolve;

	const res = resolve(kind === "chain" ? split(sel) : [sel.trim()]);
	if (res.error) return { error: res.error };

	const hits = res.hits;
	if (want === "probe") return { n: hits.length };
	window.__btHits = hits;
	if (!hits.length) {
		window.__btHit = null;
		return { n: 0, reached: want === "absent" };
	}

	const el = hits[0];
	window.__btHit = el;
	const vis = visible(el);
	const reached = want === "visible" ? vis : want === "hidden" ? !vis : want === "present";

	// Bring it into view even while still waiting: many players and lazy
	// sections only finish rendering once they are near the viewport, and the
	// box below is measured in viewport coordinates.
	if (want !== "hidden") {
		try { reveal(el); } catch (e) {}
	}

	// Something drawn on top swallows a click aimed at a point. A label that
	// belongs to the element forwards the click, so it does not count.
	const coverAt = p => {
		// Asked at document level, a point inside a shadow root lands on its host.
		const top = el.getRootNode().elementFromPoint(p.x, p.y);
		if (!top || top === el || el.contains(top) || top.contains(el)) return null;
		const label = top.closest("label");
		if (label && label.control === el) return null;
		return top;
	};
	const FRACTIONS = [[.5, .5], [.25, .5], [.75, .5], [.5, .25], [.5, .75], [.15, .15], [.85, .15], [.15, .85], [.85, .85]];
	const target = () => {
		const r = el.getBoundingClientRect();
		let first = null;
		for (const [fx, fy] of FRACTIONS) {
			const p = { x: r.left + r.width * fx, y: r.top + r.height * fy };
			if (p.x <= 0 || p.y <= 0 || p.x >= innerWidth || p.y >= innerHeight) continue;
			const cover = coverAt(p);
			if (!cover) return { p, cover: null };
			first = first || { p, cover };
		}
		return first || { p: { x: r.left + r.width / 2, y: r.top + r.height / 2 }, cover: null };
	};
	const pinned = e => {
		for (let a = e; a && a.nodeType === 1; a = a.parentElement) {
			const pos = getComputedStyle(a).position;
			if (pos === "fixed" || pos === "sticky") return true;
		}
		return false;
	};

	let hit = vis ? target() : { p: centre(el), cover: null };
	// A sticky header or a bar fixed to the viewport edge hides elements that
	// were scrolled just under it.
	if (hit.cover && want !== "hidden" && pinned(hit.cover)) {
		try { el.scrollIntoView({ block: "center", inline: "center", behavior: "instant" }); } catch (e) {}
		hit = target();
	}

	let covered = "";
	if (hit.cover) {
		const top = hit.cover;
		covered = top.tagName.toLowerCase() +
			(top.id ? "#" + top.id : "") +
			(typeof top.className === "string" && top.className.trim() ? "." + top.className.trim().split(/\s+/).join(".") : "");
	}

	return { n: hits.length, reached, visible: vis, path: cssPath(el), x: hit.p.x, y: hit.p.y, covered };
})`

// diagnoseScript explains why a selector did not resolve: how far a CSS
// selector got, which texts are actually on the page, or what covers the
// element that was found.
const diagnoseScript = `(function(sel, kind){
	const norm = s => (s == null ? "" : String(s)).replace(/\s+/g, " ").trim();
	const el = window.__btHit;

	const where = { url: location.href, title: document.title };

	const describe = e => e.tagName.toLowerCase() +
		(e.id ? "#" + CSS.escape(e.id) : "") +
		(typeof e.className === "string" && e.className.trim() ? "." + e.className.trim().split(/\s+/).map(c => CSS.escape(c)).join(".") : "");

	function uniqueSelector(e) {
		const short = e.id ? "#" + CSS.escape(e.id) : describe(e);
		try { if (document.querySelectorAll(short).length === 1) return short; } catch (x) {}
		const parts = [];
		for (let c = e; c && c.parentElement && c !== document.documentElement; c = c.parentElement) {
			let i = 1;
			for (let s = c.previousElementSibling; s; s = s.previousElementSibling) if (s.localName === c.localName) i++;
			parts.unshift(c.localName + ":nth-of-type(" + i + ")");
			if (c.id) { parts[0] = "#" + CSS.escape(c.id); break; }
		}
		return parts.join(" > ");
	}

	const shown = e => { const r = e.getBoundingClientRect(), s = getComputedStyle(e); return r.width > 0 && r.height > 0 && s.visibility !== "hidden" && s.display !== "none"; };

	function hoverRules(sheets, out) {
		for (const sheet of sheets) {
			let rules;
			try { rules = sheet.cssRules; } catch (x) { continue; }
			for (const r of rules) {
				if (r.cssRules) hoverRules([r], out);
				if (r.selectorText && r.selectorText.includes(":hover")) out.push(r.selectorText);
			}
		}
		return out;
	}

	// A rule like ".card:hover .actions" that applies to the element or the
	// ancestor hiding it reveals it on hover; the part before ":hover" is what to hover.
	function hoverTarget(el, hider) {
		const sheets = [...document.styleSheets];
		const root = el.getRootNode();
		if (root.adoptedStyleSheets) sheets.push(...root.adoptedStyleSheets);
		for (const text of hoverRules(sheets, [])) {
			for (const s of text.split(",")) {
				const at = s.indexOf(":hover");
				if (at < 0) continue;
				const plain = s.replace(/:hover/g, "").trim();
				const pre = s.slice(0, at).trim() || "*";
				try {
					if (![el, hider].some(e => e && e.matches(plain))) continue;
					const host = el.parentElement && el.parentElement.closest(pre);
					if (host && shown(host)) return host;
				} catch (x) {}
			}
		}
		return null;
	}

	if (el) {
		const r = el.getBoundingClientRect();
		const s = getComputedStyle(el);
		const reasons = [];
		if (s.display === "none") reasons.push("display:none");
		if (s.visibility === "hidden") reasons.push("visibility:hidden");
		if (s.opacity === "0") reasons.push("opacity:0");
		if (r.width === 0 || r.height === 0) reasons.push("box is " + Math.round(r.width) + "x" + Math.round(r.height));
		let hider = null, hiddenBy = "", hover = "", container = "";
		if (!shown(el)) {
			for (let c = el; c && c.nodeType === 1; c = c.parentElement || (c.getRootNode().host || null)) {
				const cs = getComputedStyle(c);
				if (cs.display === "none") hider = c;
				else if (cs.visibility === "hidden" && !(c.parentElement && getComputedStyle(c.parentElement).visibility === "hidden")) hider = hider || c;
			}
			hider = hider || el;
			if (hider !== el) hiddenBy = describe(hider) + " (" + (getComputedStyle(hider).display === "none" ? "display:none" : "visibility:hidden") + ")";
			const h = hoverTarget(el, hider);
			if (h) hover = uniqueSelector(h);
			let c = hider.parentElement;
			while (c && c !== document.body && !shown(c)) c = c.parentElement;
			if (c && c !== document.body && c !== document.documentElement) container = uniqueSelector(c);
		}
		let cover = "";
		if (r.width > 0 && r.height > 0) {
			const cx = Math.min(Math.max(r.left + r.width / 2, 1), innerWidth - 1);
			const cy = Math.min(Math.max(r.top + r.height / 2, 1), innerHeight - 1);
			const top = el.getRootNode().elementFromPoint(cx, cy);
			if (top && top !== el && !el.contains(top) && !top.contains(el)) {
				cover = top.tagName.toLowerCase() +
					(top.id ? "#" + top.id : "") +
					(typeof top.className === "string" && top.className.trim() ? "." + top.className.trim().split(/\s+/).join(".") : "");
			}
		}
		const list = el.tagName === "OPTION" && el.closest("select");
		return { ...where, found: true, reasons, cover, tag: el.tagName.toLowerCase(), hiddenBy, hover, container,
			select: list ? uniqueSelector(list) : "", option: list ? norm(el.textContent) : "" };
	}

	if (kind === "chain" && window.__btResolve) {
		const parts = window.__btSplit(sel);
		for (let i = parts.length - 1; i > 0; i--) {
			const r = window.__btResolve(parts.slice(0, i));
			if (r.hits && r.hits.length) {
				return { ...where, found: false, closest: parts.slice(0, i).join(" >> "), closestCount: r.hits.length };
			}
		}
		return { ...where, found: false };
	}

	if (kind === "css") {
		// Strip the selector from the right until something matches, so the
		// report names the part that is wrong.
		const parts = sel.trim().split(/\s+(?![^\[]*\])/);
		for (let i = parts.length - 1; i > 0; i--) {
			const prefix = parts.slice(0, i).join(" ");
			let n = 0;
			try { n = document.querySelectorAll(prefix).length; } catch (e) { continue; }
			if (n) return { ...where, found: false, closest: prefix, closestCount: n };
		}
		return { ...where, found: false };
	}

	if (kind === "text") {
		const want = norm(sel.slice(5)).toLowerCase();
		const words = want.split(" ").filter(w => w.length > 2);
		const seen = new Set();
		const out = [];
		for (const e of document.querySelectorAll("button, a, input, [role=button], summary, label, h1, h2, h3")) {
			if (!shown(e)) continue;
			const t = norm(e.tagName === "INPUT" ? (e.value || e.placeholder) : e.textContent);
			if (!t || t.length > 60 || seen.has(t)) continue;
			seen.add(t);
			const hit = words.some(w => t.toLowerCase().includes(w));
			out.push({ t, hit });
		}
		out.sort((a, b) => (b.hit ? 1 : 0) - (a.hit ? 1 : 0));
		return { ...where, found: false, texts: out.slice(0, 8).map(o => o.t) };
	}

	return { ...where, found: false };
})`

type findResult struct {
	N       int     `json:"n"`
	Reached bool    `json:"reached"`
	Visible bool    `json:"visible"`
	Covered string  `json:"covered"`
	Path    string  `json:"path"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Error   string  `json:"error"`
}

type diagResult struct {
	URL          string   `json:"url"`
	Title        string   `json:"title"`
	Found        bool     `json:"found"`
	Reasons      []string `json:"reasons"`
	Cover        string   `json:"cover"`
	Tag          string   `json:"tag"`
	HiddenBy     string   `json:"hiddenBy"`
	Hover        string   `json:"hover"`
	Container    string   `json:"container"`
	Closest      string   `json:"closest"`
	ClosestCount int      `json:"closestCount"`
	Texts        []string `json:"texts"`
	Select       string   `json:"select"`
	Option       string   `json:"option"`
}

// Locate polls until the selector reaches the wanted state and returns the
// match. The active tab is looked up again while polling, so an element that
// only appears in a tab opened meanwhile is still found. On failure it prints a
// report naming the tab, the state of the element and what to try instead, then
// ends the process.
func Locate(ctx context.Context, s *browser.Session, sel, want string) *Match {
	m, err := TryLocate(ctx, s, sel, want)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	return m
}

// TryLocate is Locate without the exit, for callers that recover from a miss.
func TryLocate(ctx context.Context, s *browser.Session, sel, want string) (*Match, error) {
	kind := SelectorKind(sel)
	script := fmt.Sprintf("(%s)(%s, %s, %s)", findScript, jsonStr(sel), jsonStr(kind), jsonStr(want))

	deadline := budgetDeadline(ctx)
	start := time.Now()
	var (
		tabCtx   context.Context
		lastLook time.Time
		last     findResult
		lastErr  error
		scan     scanner
	)

	for {
		if tabCtx == nil || time.Since(lastLook) > retargetInterval {
			if c, err := s.ActiveTab(); err == nil && c != nil {
				tabCtx = c
			}
			lastLook = time.Now()
		}
		if tabCtx == nil {
			return nil, errors.New("no browser tab is open")
		}

		var raw []byte
		err := runWithin(tabCtx, max(time.Until(deadline), lastLookGrace), evalInto(script, &raw))
		if err != nil {
			lastErr = err
			// The tab may have gone away under us, so look again at which one
			// is in front before the next attempt.
			lastLook = time.Time{}
		} else {
			lastErr = nil
			last = findResult{}
			if json.Unmarshal(raw, &last) == nil {
				if last.Error != "" {
					return nil, fmt.Errorf("%s: %s", sel, last.Error)
				}
				if last.Reached {
					return &Match{
						Count: last.N, Path: last.Path, X: last.X, Y: last.Y,
						Visible: last.Visible, Covered: last.Covered, Tab: tabCtx,
					}, nil
				}
			}
		}

		if !time.Now().Before(deadline) {
			if lastErr != nil {
				return nil, fmt.Errorf("%s\n  while looking for %s\n  check `browser-tools tab` to see which tabs are left", explainTabError(lastErr), sel)
			}
			scan.restore(tabCtx)
			return nil, locateError(tabCtx, sel, kind, want, last, s, &scan)
		}
		if err == nil && last.N == 0 && want != StateAbsent && time.Since(start) > scanAfter {
			scan.step(tabCtx)
		}
		time.Sleep(pollInterval)
	}
}

// scanAfter is how long a selector may stay unmatched before the page is
// scrolled through to wake up lazily rendered content.
const scanAfter = 700 * time.Millisecond

// scanSteps is how many positions the page is walked through, top to bottom.
const scanSteps = 6

// scanner scrolls the page in stages while a selector stays unmatched, because
// plenty of sites only build a section once it comes near the viewport. The
// original position is put back when the search fails.
type scanner struct {
	at          int
	used        bool
	origin      float64
	restored    bool
	startHeight float64
	endHeight   float64
}

func (s *scanner) step(tabCtx context.Context) {
	if s.at > scanSteps {
		return
	}
	if !s.used {
		_ = RunBounded(tabCtx, evalInto(`window.scrollY`, &s.origin))
		_ = RunBounded(tabCtx, evalInto(`document.documentElement.scrollHeight`, &s.startHeight))
		s.used = true
	}
	frac := float64(s.at) / scanSteps
	s.at++
	_ = RunBounded(tabCtx, evalInto(fmt.Sprintf(
		`window.scrollTo({top: (document.documentElement.scrollHeight - innerHeight) * %g, behavior: "instant"}), document.documentElement.scrollHeight`, frac), &s.endHeight))
}

// grew tells a page that loads more content at its end, where scrolling
// through never reaches the bottom.
func (s *scanner) grew() bool {
	return s.startHeight > 0 && s.endHeight > s.startHeight*1.5
}

func (s *scanner) restore(tabCtx context.Context) {
	if !s.used || s.restored {
		return
	}
	s.restored = true
	_ = RunBounded(tabCtx, evalInto(fmt.Sprintf(
		`window.scrollTo({top: %g, behavior: "instant"})`, s.origin), nil))
}

// budgetDeadline leaves the watchdog a margin, so a command always reports its
// own precise error before the global timeout kills the process.
func budgetDeadline(ctx context.Context) time.Time {
	d, ok := ctx.Deadline()
	if !ok {
		return time.Now().Add(10 * time.Second)
	}
	return d.Add(-600 * time.Millisecond)
}

// locateError renders the failure report.
func locateError(tabCtx context.Context, sel, kind, want string, last findResult, s *browser.Session, scan *scanner) error {
	var b strings.Builder

	tabs, _ := s.Tabs()
	sels := []string{sel}
	if alt := textAlternative(sel, kind); alt != "" {
		sels = append(sels, alt)
	}
	var elsewhere <-chan []tabHit
	if last.N == 0 {
		elsewhere = probeOtherTabs(s, tabs, chromedp.FromContext(tabCtx).Target.TargetID, sels)
	}

	var diag diagResult
	var raw []byte
	if err := RunBounded(tabCtx, evalInto(
		fmt.Sprintf("(%s)(%s, %s)", diagnoseScript, jsonStr(sel), jsonStr(kind)), &raw)); err == nil {
		_ = json.Unmarshal(raw, &diag)
	}

	switch {
	case last.N == 0:
		fmt.Fprintf(&b, "nothing matches %s\n", sel)
	case want == StateVisible:
		fmt.Fprintf(&b, "%s matches %d element(s) but none is visible\n", sel, last.N)
	default:
		fmt.Fprintf(&b, "%s did not become %s (%d match(es))\n", sel, want, last.N)
	}

	fmt.Fprintf(&b, "  tab: %s (%s)\n", firstNonEmpty(diag.Title, "no title"), firstNonEmpty(diag.URL, "unknown URL"))

	if diag.Found {
		if len(diag.Reasons) > 0 {
			fmt.Fprintf(&b, "  the <%s> is there but %s\n", diag.Tag, strings.Join(diag.Reasons, ", "))
		}
		if diag.HiddenBy != "" {
			fmt.Fprintf(&b, "  hidden by its ancestor %s\n", diag.HiddenBy)
		}
		switch {
		case want == StateAbsent:
			if len(diag.Reasons) > 0 {
				fmt.Fprintf(&b, "  it is hidden but still in the page; `browser-tools wait '%s' --hidden` waits for that\n", sel)
			}
		case diag.Select != "" && want == StateVisible:
			fmt.Fprintf(&b, "  it is an option of a list; pick it with `browser-tools select '%s' '%s'`\n", diag.Select, diag.Option)
		case diag.Hover != "" && want == StateVisible:
			fmt.Fprintf(&b, "  it shows on hover: run `browser-tools mouse hover '%s'` first\n", diag.Hover)
		case diag.Container != "" && want == StateVisible:
			fmt.Fprintf(&b, "  if it only shows on hover or after opening a menu, act on '%s' first\n", diag.Container)
		}
		if diag.Cover != "" {
			fmt.Fprintf(&b, "  %s lies on top of it; close or click that first%s\n", diag.Cover, forceNote(", or pass --force"))
		} else if len(diag.Reasons) > 0 && want == StateVisible && diag.Select == "" {
			fmt.Fprint(&b, forceNote("  --force acts on it through JavaScript while it stays hidden\n"))
		}
	}
	if diag.Closest != "" {
		fmt.Fprintf(&b, "  closest hit: %q matches %d element(s)\n", diag.Closest, diag.ClosestCount)
	}
	if len(diag.Texts) > 0 {
		fmt.Fprintf(&b, "  texts on the page: %s\n", strings.Join(quoteAll(diag.Texts), ", "))
	}
	if last.N == 0 && len(sels) > 1 {
		if n := probe(tabCtx, sels[1], probePatience); n > 0 {
			fmt.Fprintf(&b, "  as CSS this looks for a <%s> tag; %q matches %d element(s) here\n", strings.Fields(sel)[0], sels[1], n)
		}
	}

	switch {
	case scan.grew():
		fmt.Fprintf(&b, "  the page grew from %.0f to %.0f px while it was scrolled through, so it keeps loading more at the end;\n  `browser-tools scroll --bottom` loads the next batch, and `browser-tools network` shows the requests that carry the data\n", scan.startHeight, scan.endHeight)
	case scan.used:
		fmt.Fprintf(&b, "  the whole page was scrolled through, so lazily rendered parts had a chance to appear\n")
	}
	var hits []tabHit
	if elsewhere != nil {
		hits = <-elsewhere
	}
	for _, h := range hits {
		fmt.Fprintf(&b, "  %q matches in tab %d (%s): run `browser-tools tab --activate %d`\n",
			h.sel, h.idx, firstNonEmpty(truncate(h.title, 40), "no title"), h.idx)
	}
	if len(hits) == 0 && len(tabs) > 1 {
		fmt.Fprintf(&b, "  %d tabs are open; `browser-tools tab` lists them in case this is the wrong one\n", len(tabs))
	}
	return errors.New(strings.TrimSuffix(b.String(), "\n"))
}

// probePatience bounds the look into each tab once the wait is over; the report
// has to be out before the watchdog fires.
const probePatience = 500 * time.Millisecond

// maxProbedTabs caps how many other tabs a failed search looks into.
const maxProbedTabs = 10

type tabHit struct {
	idx   int
	title string
	sel   string
}

// probe counts the matches of a selector without scrolling or waiting.
func probe(tabCtx context.Context, sel string, d time.Duration) int {
	script := fmt.Sprintf("(%s)(%s, %s, %s)", findScript, jsonStr(sel), jsonStr(SelectorKind(sel)), jsonStr("probe"))
	var res findResult
	var raw []byte
	if runWithin(tabCtx, d, evalInto(script, &raw)) != nil || json.Unmarshal(raw, &res) != nil {
		return 0
	}
	return res.N
}

// probeOtherTabs looks for the selectors in every other tab at once and
// reports the first one that matches per tab.
func probeOtherTabs(s *browser.Session, tabs []browser.TabInfo, current target.ID, sels []string) <-chan []tabHit {
	out := make(chan []tabHit, 1)
	go func() {
		var mu sync.Mutex
		found := make([]*tabHit, len(tabs))
		var wg sync.WaitGroup
		probed := 0
		for i, t := range tabs {
			if target.ID(t.ID) == current || probed == maxProbedTabs {
				continue
			}
			probed++
			wg.Go(func() {
				tabCtx := s.Tab(target.ID(t.ID))
				for _, sel := range sels {
					if probe(tabCtx, sel, probePatience) > 0 {
						mu.Lock()
						found[i] = &tabHit{idx: i + 1, title: t.Title, sel: sel}
						mu.Unlock()
						return
					}
				}
			})
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(probePatience + 200*time.Millisecond):
		}
		var hits []tabHit
		mu.Lock()
		for _, h := range found {
			if h != nil {
				hits = append(hits, *h)
			}
		}
		mu.Unlock()
		out <- hits
	}()
	return out
}

// textAlternative returns the text= form of a CSS selector that reads like a
// visible label ("Feed suchen", "Speichern"), or "" when it looks like CSS.
func textAlternative(sel, kind string) string {
	s := strings.TrimSpace(sel)
	if kind != "css" || s == "" || strings.ContainsAny(s, ".#[]>:=*+~()\"'") {
		return ""
	}
	prose := strings.Contains(s, " ")
	for _, r := range s {
		if unicode.IsUpper(r) || r > unicode.MaxASCII {
			prose = true
		}
	}
	if !prose {
		return ""
	}
	return "text=" + s
}

// forceAvailable is set by commands that take --force, so the failure report
// only suggests it where it exists.
var forceAvailable bool

func forceNote(s string) string {
	if forceAvailable {
		return s
	}
	return ""
}

func quoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
