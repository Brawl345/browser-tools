# AGENTS.md: browser-tools

This folder contains the "browser-tools" skill, which allows AI agents such as Claude to use the Chrome browser to perform various actions. The scripts should always follow the same structure.

`SKILL.md` contains a short description of each tool, which has to stay concise because it is loaded into the context window. A full description can be found in `REFERENCE.md`. A short description of each script must be written in `README.md`.

Every command has to come back with a result inside `--timeout`. Waiting for an element or a page load is part of that; waiting without a bound is a bug.

## Architecture

`browser.Session` owns the connection. It allocates the chromedp browser by hand, so `Target.getTargets` and the Extensions domain are reachable without opening a tab, and it caches one attached context per tab.

`cmd/locate.go` is the single selector engine. Every command that takes a selector goes through `Locate`, which polls one in-page script handling CSS, XPath and `text=`, re-resolves the current tab while it waits, and renders the failure report. Commands act on what it returns: `Match.X/Y` for pointer events, `window.__btHit` for JS, `Match.Path` where chromedp needs a CSS selector.

`browser/tabs.go` decides the current tab from a per-port state file, because CDP cannot tell which tab is selected: `visibilityState` and `hasFocus()` lie while the window is covered or in the background, and `getTargets` order is not creation order. Input sent to a tab in the background of its window hangs, so a tab that becomes current without the user's doing is activated.

On macOS Chrome launches with `--no-startup-window` and gets its first window over CDP, because its own startup window activates the app. `browser.KeepFront` wraps `Target.activateTarget` and re-activates the previously frontmost app. `Page.navigate` never raises the window; `Target.createTarget` raises it unless the request carries `focus: false`, so every call sends `Focus: new(false)` (an unset `*bool` is left out of the request).

`cmd/settle.go` holds the waiting that follows an action: `SettleAfter` around anything that changes the page, `WaitLoaded` after a navigation.

## Build

```bash
go build -o scripts/browser-tools .
go test -shuffle=on ./...   # e2e tests start their own Chrome on port 9444 with a temp profile
go test -short ./...        # unit tests only, no browser
./e2e/docker-test.sh -run 'TestNavigate'   # e2e in an amd64 container with Chrome on xvfb, no window on the desktop
```

The e2e tests run the built binary and check its output, so they need no change when the internals do. Every test starts with `reset` or `open` and must pass alone with `-run`.

## References

* [Skills documentation](https://docs.claude.com/en/docs/claude-code/skills)
* [chromerdp docs](https://pkg.go.dev/github.com/chromedp/chromedp)

## Common pitfalls

## Do not query the JSON API manually

Never query the Chrome RDP API manually.

## Tab contexts

Create tab contexts only through `browser.AttachTab` (or `Session.Tab`). It adds `chromedp.WithDetachOnCancel()`, because without it ending a `WithTargetID` context closes the user's tab, and child contexts do not inherit the option. It also attaches with a call that carries no deadline: chromedp runs a target's read loop on the context of the first call, and once that deadline passes the tab never answers again. Deadlines belong on later calls only.

Tab contexts derive from the session's browser context, so all of them share one websocket.

## Per-session CDP state

Every command is its own process, so anything a CDP session sets (Emulation overrides, enabled domains) ends with it. `resize` therefore runs a detached `emulation-holder`. Chrome reports a JS dialog only to sessions that had `Page` enabled when it opened, and `Page.enable` blocks while one is open, so a detached `dialog-keeper` answers dialogs that open between commands. Choosing the active tab already attaches and sends `Runtime.enable`, so a listener for replayed console messages has to toggle `Runtime.disable`/`enable` itself.

## Bound every round trip to a tab

A tab whose page is busy or shows a dialog never answers. Use `cmd.RunBounded` instead of `chromedp.Do` for anything aimed at a tab: it waits for the attach and ends the call with a deadline derived from the tab context, which ends only that call. A tab that closes itself (a Tampermonkey install dialog vanishes the moment the button is clicked) ends a waiting call with `chromedp.ErrTargetDetached`, which `RunBounded` reports as `ErrTabClosed`.
