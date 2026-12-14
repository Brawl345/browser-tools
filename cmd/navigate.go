package cmd

import (
	"context"
	"errors"
	"fmt"
	neturl "net/url"
	"os"
	"strings"
	"time"

	"browser-tools/browser"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	flag "github.com/spf13/pflag"
)

func Navigate(ctx context.Context, variant string, port int, args []string) {
	fs := flag.NewFlagSet("navigate", flag.ExitOnError)
	newTab := fs.Bool("new-tab", false, "open the URL in a new tab instead of reusing the current one")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: browser-tools navigate [--new-tab] <url>")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "Waits for the page to load and go quiet before returning.")
		fmt.Fprintln(os.Stderr)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}
	if fs.NArg() < 1 {
		fs.Usage()
		os.Exit(1)
	}

	rawURL := normalizeURL(fs.Arg(0))

	s := MustSession(ctx, variant, port)

	var tabCtx context.Context
	if *newTab {
		var err error
		if tabCtx, err = s.NewTab(); err != nil {
			fail("cannot open a tab: %v", err)
		}
		if err := RunBounded(tabCtx, browser.SelectCurrentTab()); err != nil {
			fail("%v", err)
		}
	} else {
		tabCtx = MustTab(s)
	}

	var before string
	_ = runWithin(tabCtx, time.Second, evalInto(`location.href`, &before))

	w := watch(tabCtx)
	errText, err := startNavigate(ctx, tabCtx, rawURL)
	if err != nil {
		fail("%v", err)
	}
	switch {
	case errText == "net::ERR_ABORTED":
		fmt.Printf("Navigated to %s, but Chrome stopped loading it (a download, or the page went elsewhere)\n", rawURL)
		return
	case errText == "net::ERR_BLOCKED_BY_CLIENT":
		if note := tabSwitchNote(s, tabCtx); note != "" {
			fmt.Printf("An extension took over %s. %s\n", rawURL, note)
			return
		}
		fail("an extension blocked %s (net::ERR_BLOCKED_BY_CLIENT)", rawURL)
	case errText != "":
		fail("%s did not load: %s", rawURL, errText)
	}

	loaded := WaitLoaded(ctx, tabCtx, w)
	var after string
	_ = runWithin(tabCtx, time.Second, evalInto(`location.href`, &after))
	line := "Navigated to " + rawURL
	// While the page still loads, location.href may still be the old page.
	if after != "" && !sameURL(after, rawURL) && (loaded || after != before) {
		line += ", which redirected to " + after
	}
	if !loaded {
		line += stillLoading
	}
	if note := tabSwitchNote(s, tabCtx); note != "" {
		line += ". " + note
	}
	fmt.Println(line)
}

// navigateGrace is kept free at the end of the budget for the check whether
// the tab still answers.
const navigateGrace = 500 * time.Millisecond

// startNavigate waits for Page.navigate, which only answers once the server
// responds, so a slow or unreachable host gets the whole budget.
func startNavigate(ctx, tabCtx context.Context, url string) (string, error) {
	bound := time.Until(budgetDeadline(ctx)) - navigateGrace
	res, err := browser.RunWithin(tabCtx, bound, command(page.Navigate, page.NavigateParams{URL: url}))
	switch {
	case err == nil:
		return res.ErrorText, nil
	case errors.Is(err, chromedp.ErrTargetDetached), tabDetached(tabCtx):
		return "", ErrTabClosed
	case errors.Is(err, browser.ErrStillAttaching):
		return "", ErrTabStalled
	case errors.Is(err, context.DeadlineExceeded):
		// A pending navigation blocks scripts and new connections to the tab
		// until the server answers, so it is cancelled.
		if runWithin(tabCtx, navigateGrace, call(page.StopLoading, cdp.Empty{})) != nil {
			return "", ErrTabStalled
		}
		host := url
		if u, perr := neturl.Parse(url); perr == nil && u.Host != "" {
			host = u.Host
		}
		return "", fmt.Errorf("%s did not answer within %s, so loading was stopped; a longer --timeout gives it more time", host, bound.Round(time.Second))
	}
	return "", err
}

func sameURL(a, b string) bool {
	trim := func(s string) string {
		s, _, _ = strings.Cut(s, "#")
		if u, err := neturl.PathUnescape(s); err == nil {
			s = u
		}
		return strings.TrimSuffix(s, "/")
	}
	return trim(a) == trim(b)
}

const stillLoading = " (still loading; `wait <selector>` or a longer --timeout gives it more time)"

// opaqueSchemes are URL schemes written without "//".
var opaqueSchemes = []string{"about:", "data:", "blob:", "javascript:", "view-source:", "mailto:"}

// normalizeURL adds a scheme to a bare host: http for local addresses, https
// for everything else.
func normalizeURL(raw string) string {
	if strings.Contains(raw, "://") {
		return raw
	}
	lower := strings.ToLower(raw)
	for _, s := range opaqueSchemes {
		if strings.HasPrefix(lower, s) {
			return raw
		}
	}
	host := strings.SplitN(strings.SplitN(lower, "/", 2)[0], ":", 2)[0]
	if host == "localhost" || host == "127.0.0.1" || strings.HasSuffix(host, ".localhost") {
		return "http://" + raw
	}
	return "https://" + raw
}

func report(verb, url string, loaded bool) {
	if loaded {
		fmt.Printf("%s %s\n", verb, url)
		return
	}
	fmt.Printf("%s %s%s\n", verb, url, stillLoading)
}

func Reload(ctx context.Context, variant string, port int, args []string) {
	fs := flag.NewFlagSet("reload", flag.ExitOnError)
	hard := fs.Bool("hard", false, "bypass the cache")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: browser-tools reload [--hard]")
		fmt.Fprintln(os.Stderr)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}

	s := MustSession(ctx, variant, port)
	tabCtx := MustTab(s)

	w := watch(tabCtx)
	if err := RunBounded(tabCtx, call(page.Reload, page.ReloadParams{IgnoreCache: hard})); err != nil {
		fail("%v", err)
	}

	var url string
	_ = RunBounded(tabCtx, evalInto(`location.href`, &url))
	report("Reloaded", url, WaitLoaded(ctx, tabCtx, w))
}
