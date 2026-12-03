package browser

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// extensionWait bounds how long a fresh launch waits for extension workers to
// start. extensionSettle follows, because a worker keeps initialising
// asynchronously after its top-level code ran: Tampermonkey needed about 0.6s
// before it caught a .user.js.
const (
	extensionWait   = 5 * time.Second
	extensionSettle = 1500 * time.Millisecond
)

// waitForExtensions returns once every installed extension with a background
// script has had time to set itself up. Until then an extension misses what
// the first command does: Tampermonkey lets a .user.js load as plain text.
func waitForExtensions(variant string, port int, args []string) {
	pending := backgroundExtensions(UserDataDir(variant))
	for _, id := range loadedExtensions(args) {
		pending[id] = true
	}
	if len(pending) == 0 {
		return
	}
	brCtx, err := connect(context.Background(), port)
	if err != nil {
		return
	}
	deadline := time.Now().Add(extensionWait)
	attached := map[string]context.Context{}
	for len(pending) > 0 && time.Now().Before(deadline) {
		all, err := chromedp.CallBrowser(brCtx, target.GetTargets, target.GetTargetsParams{})
		if err != nil {
			return
		}
		for _, t := range all.TargetInfos {
			if t.Type != "service_worker" && t.Type != "background_page" {
				continue
			}
			id, ok := extensionID(t.URL)
			if !ok || !pending[id] {
				continue
			}
			if attached[id] == nil {
				attached[id] = AttachTab(brCtx, t.TargetID)
			}
			// A worker answers only once its top-level code has run.
			if _, err := RunWithin(attached[id], time.Until(deadline), chromedp.Evaluate[int](`1`)); err == nil {
				delete(pending, id)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(extensionSettle)
}

func extensionID(url string) (string, bool) {
	rest, ok := strings.CutPrefix(url, "chrome-extension://")
	if !ok {
		return "", false
	}
	id, _, _ := strings.Cut(rest, "/")
	return id, id != ""
}

// backgroundExtensions lists the enabled extensions of a profile that come
// with a background script. Built-in component extensions are left out.
func backgroundExtensions(userDataDir string) map[string]bool {
	out := map[string]bool{}
	for _, name := range []string{"Secure Preferences", "Preferences"} {
		data, err := os.ReadFile(filepath.Join(userDataDir, "Default", name))
		if err != nil {
			continue
		}
		var prefs struct {
			Extensions struct {
				Settings map[string]struct {
					Location       int             `json:"location"`
					DisableReasons json.RawMessage `json:"disable_reasons"`
					Manifest       struct {
						Background json.RawMessage `json:"background"`
					} `json:"manifest"`
				} `json:"settings"`
			} `json:"extensions"`
		}
		if json.Unmarshal(data, &prefs) != nil {
			continue
		}
		for id, s := range prefs.Extensions.Settings {
			const component, externalComponent = 5, 10
			if s.Location == component || s.Location == externalComponent {
				continue
			}
			if len(s.Manifest.Background) == 0 || !noReasons(s.DisableReasons) {
				continue
			}
			out[id] = true
		}
	}
	return out
}

// An extension from --load-extension can be missing from the profile, so its ID is derived from the flag.
func loadedExtensions(args []string) []string {
	var ids []string
	for _, arg := range args {
		list, ok := strings.CutPrefix(arg, "--load-extension=")
		if !ok {
			continue
		}
		for dir := range strings.SplitSeq(list, ",") {
			if id, ok := unpackedExtensionID(dir); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func unpackedExtensionID(dir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return "", false
	}
	var manifest struct {
		Key        string          `json:"key"`
		Background json.RawMessage `json:"background"`
	}
	if json.Unmarshal(data, &manifest) != nil || len(manifest.Background) == 0 {
		return "", false
	}
	if manifest.Key != "" {
		key, err := base64.StdEncoding.DecodeString(manifest.Key)
		if err != nil {
			return "", false
		}
		return extensionIDFor(key), true
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	if runtime.GOOS == "windows" {
		var b []byte
		for _, u := range utf16.Encode([]rune(strings.ToLower(abs))) {
			b = append(b, byte(u), byte(u>>8))
		}
		return extensionIDFor(b), true
	}
	return extensionIDFor([]byte(abs)), true
}

// extensionIDFor maps the first 16 bytes of a SHA-256 to the letters a–p, as Chrome does.
func extensionIDFor(b []byte) string {
	sum := sha256.Sum256(b)
	id := make([]byte, 32)
	for i, c := range hex.EncodeToString(sum[:16]) {
		if c <= '9' {
			id[i] = byte('a' + c - '0')
		} else {
			id[i] = byte('a' + 10 + c - 'a')
		}
	}
	return string(id)
}

func noReasons(raw json.RawMessage) bool {
	r := strings.TrimSpace(string(raw))
	return r == "" || r == "[]" || r == "0" || r == "null"
}
