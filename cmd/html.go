package cmd

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/chromedp/chromedp"
	flag "github.com/spf13/pflag"
)

func HTML(ctx context.Context, variant string, port int, args []string) {
	fs := flag.NewFlagSet("html", flag.ExitOnError)
	filter := fs.String("filter", "", "regex filter")
	lines := fs.Int("lines", 5, "context lines around each match")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: browser-tools html [--filter <regex>] [--lines <n>]")
		fmt.Fprintln(os.Stderr)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}

	tabCtx := MustTab(MustSession(ctx, variant, port))

	var html string
	if err := RunBounded(tabCtx, into(chromedp.OuterHTML(chromedp.CSS("html")), &html)); err != nil {
		fmt.Fprintf(os.Stderr, "error getting HTML: %v\n", err)
		os.Exit(1)
	}

	if *filter == "" {
		fmt.Println(html)
		return
	}

	out, err := filterWithContext(html, *filter, *lines)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if out == "" {
		fmt.Fprintln(os.Stderr, "no matches found")
		os.Exit(1)
	}
	fmt.Print(out)
}

func filterWithContext(text, pattern string, contextLines int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regex: %w", err)
	}

	lines := strings.Split(text, "\n")

	var ranges [][2]int
	for i, line := range lines {
		if re.MatchString(line) {
			ranges = append(ranges, [2]int{
				max(0, i-contextLines),
				min(len(lines)-1, i+contextLines),
			})
		}
	}

	if len(ranges) == 0 {
		return "", nil
	}

	merged := [][2]int{ranges[0]}
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r[0] <= last[1]+1 {
			last[1] = max(last[1], r[1])
		} else {
			merged = append(merged, r)
		}
	}

	var sb strings.Builder
	for i, r := range merged {
		if i > 0 {
			sb.WriteString("--\n")
		}
		for _, line := range lines[r[0] : r[1]+1] {
			sb.WriteString(clipLine(line, re))
			sb.WriteByte('\n')
		}
		if sb.Len() > filterOutputCap {
			cut := strings.LastIndexByte(sb.String()[:filterOutputCap], '\n') + 1
			return sb.String()[:cut] + fmt.Sprintf("… cut off after %d KB; a narrower --filter or fewer --lines shows the rest\n", filterOutputCap/1000), nil
		}
	}
	return sb.String(), nil
}

// Minified pages put the whole document on a few lines, so long lines are
// cut down to the text around each match.
const (
	longLine        = 400
	snippetRadius   = 120
	snippetsPerLine = 10
	filterOutputCap = 20000
)

func clipLine(line string, re *regexp.Regexp) string {
	if len(line) <= longLine {
		return line
	}
	hits := re.FindAllStringIndex(line, -1)
	if len(hits) == 0 {
		return line[:runeStart(line, longLine/2)] + "…"
	}
	var windows [][2]int
	for _, h := range hits {
		from, to := runeStart(line, h[0]-snippetRadius), runeStart(line, h[1]+snippetRadius)
		if n := len(windows); n > 0 && from <= windows[n-1][1] {
			windows[n-1][1] = to
			continue
		}
		windows = append(windows, [2]int{from, to})
	}
	var sb strings.Builder
	for i, w := range windows {
		if i == snippetsPerLine {
			fmt.Fprintf(&sb, " (%d more matches on this line)", len(windows)-i)
			break
		}
		if w[0] > 0 {
			sb.WriteString("…")
		}
		sb.WriteString(line[w[0]:w[1]])
		if w[1] < len(line) && (i == len(windows)-1 || i == snippetsPerLine-1) {
			sb.WriteString("…")
		}
	}
	return sb.String()
}

func runeStart(s string, i int) int {
	i = min(max(i, 0), len(s))
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}
