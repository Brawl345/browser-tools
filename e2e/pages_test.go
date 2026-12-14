package e2e

import (
	"net"
	"strings"
	"testing"
)

func TestNavigate(t *testing.T) {
	reset(t)
	r := ok(t, "navigate", pageURL("/list.html"))
	contains(t, r, "Navigated to", "/list.html")
	if got := ok(t, "evaluate-js", "document.title").stdout; strings.TrimSpace(got) != "Products" {
		t.Errorf("title = %q", got)
	}
}

func TestNavigateFollowsRedirect(t *testing.T) {
	reset(t)
	contains(t, ok(t, "navigate", pageURL("/redirect")), "which redirected to "+pageURL("/list.html"))
	lacks(t, ok(t, "navigate", pageURL("/list.html")), "redirected")
	if got := strings.TrimSpace(ok(t, "evaluate-js", "location.pathname").stdout); got != "/list.html" {
		t.Errorf("pathname after redirect = %q", got)
	}
}

func TestNavigateWaitsForSlowPage(t *testing.T) {
	reset(t)
	ok(t, "navigate", pageURL("/slow"))
	r := ok(t, "element", "#slow", "--attr", "text")
	if strings.TrimSpace(r.stdout) != "done" {
		t.Errorf("#slow = %q", r.stdout)
	}
}

func TestNavigateToAHostThatDoesNotAnswer(t *testing.T) {
	reset(t)
	r := fails(t, "--timeout", "3s", "navigate", pageURL("/hang"))
	contains(t, r, "did not answer within", "loading was stopped", "a longer --timeout")
	lacks(t, r, "stopped answering", watchdogMessage)
	equal(t, "title after the stopped load", js(t, "document.title"), "")
	contains(t, ok(t, "navigate", pageURL("/list.html")), "Navigated to")
}

func TestNavigateReportsNetworkErrors(t *testing.T) {
	reset(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String() + "/"
	_ = l.Close()
	contains(t, fails(t, "navigate", closed), "did not load: net::ERR_CONNECTION_REFUSED")
}

func TestNavigateOpaqueURLs(t *testing.T) {
	reset(t)
	ok(t, "navigate", "data:text/html,<p id=d>data page</p>")
	contains(t, ok(t, "element", "#d", "--attr", "text"), "data page")
	ok(t, "navigate", "about:blank")
	contains(t, ok(t, "evaluate-js", "location.href"), "about:blank")
}

func TestReload(t *testing.T) {
	open(t, "/list.html")
	ok(t, "evaluate-js", "window.marker = 1")
	ok(t, "reload")
	if got := strings.TrimSpace(ok(t, "evaluate-js", "typeof window.marker").stdout); got != "undefined" {
		t.Errorf("window state survived reload: typeof marker = %q", got)
	}
	ok(t, "reload", "--hard")
}
