package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	flag "github.com/spf13/pflag"
)

func EvaluateJS(ctx context.Context, variant string, port int, args []string) {
	fs := flag.NewFlagSet("evaluate-js", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: browser-tools evaluate-js [JAVASCRIPT]")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "JAVASCRIPT is inline code, a path to a .js file, or '-' to read from stdin.")
		fmt.Fprintln(os.Stderr, "Top-level await and return work. A string prints as is, anything else as JSON.")
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}

	jsCode, err := loadJS(fs.Args())
	if err != nil {
		fail("%v", err)
	}

	tabCtx := MustTab(MustSession(ctx, variant, port))

	var out string
	var exc *runtime.ExceptionDetails
	lineOffset := int64(0)
	err = chromedp.Do(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		var err error
		out, exc, err = evaluate(ctx, t, jsCode, true)
		if err == nil && exc != nil && isIllegalReturn(exc) {
			// REPL mode does not await the promise an async wrapper returns.
			out, exc, err = evaluate(ctx, t, "(async () => {\n"+jsCode+"\n})()", false)
			lineOffset = 1
		}
		return err
	}))
	if err != nil {
		fmt.Fprintf(os.Stderr, "evaluate error: %v\n", explainTabError(err))
		os.Exit(1)
	}
	if exc != nil {
		fmt.Fprintf(os.Stderr, "evaluate error: %s\n", exceptionText(exc))
		if strings.HasPrefix(exceptionText(exc), "SyntaxError") {
			fmt.Fprint(os.Stderr, syntaxExcerpt(jsCode, exc.LineNumber-lineOffset, exc.ColumnNumber))
		}
		os.Exit(1)
	}

	if out != "" {
		fmt.Println(out)
	}
}

// excerptWidth is how much of a long line (inlined JSON, minified code) is
// shown around the column of a syntax error.
const excerptWidth = 100

func syntaxExcerpt(js string, line, col int64) string {
	lines := strings.Split(js, "\n")
	if line < 0 || int(line) >= len(lines) {
		return ""
	}
	src := []rune(lines[line])
	c := int(min(max(col, 0), int64(len(src))))
	from := max(0, c-excerptWidth/2)
	to := min(len(src), from+excerptWidth)
	prefix, suffix := "", ""
	if from > 0 {
		prefix = "…"
	}
	if to < len(src) {
		suffix = "…"
	}
	label := fmt.Sprintf("  line %d: ", line+1)
	pad := len([]rune(label)) + len([]rune(prefix)) + c - from
	return fmt.Sprintf("%s%s%s%s\n%s^\n", label, prefix, string(src[from:to]), suffix, strings.Repeat(" ", pad))
}

func evaluate(ctx context.Context, t cdp.Session, js string, repl bool) (string, *runtime.ExceptionDetails, error) {
	ev, err := cdp.Call(ctx, t, runtime.Evaluate, runtime.EvaluateParams{Expression: js, ReplMode: new(repl), AwaitPromise: new(true)})
	if err != nil || ev.ExceptionDetails != nil {
		return "", ev.ExceptionDetails, err
	}
	res := ev.Result
	if res.Subtype == runtime.RemoteObjectSubtypePromise {
		aw, err := cdp.Call(ctx, t, runtime.AwaitPromise, runtime.AwaitPromiseParams{PromiseObjectID: res.ObjectID})
		if err != nil || aw.ExceptionDetails != nil {
			return "", aw.ExceptionDetails, err
		}
		res = aw.Result
	}
	if res.Type != runtime.RemoteObjectTypeObject || res.ObjectID == "" || res.Subtype == runtime.RemoteObjectSubtypeNode {
		return formatResult(res), nil, nil
	}
	val, verr := cdp.Call(ctx, t, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		FunctionDeclaration: `function() { return this; }`,
		ObjectID:            res.ObjectID,
		ReturnByValue:       new(true),
	})
	if verr != nil || val.ExceptionDetails != nil || (string(val.Result.Value) == "{}" && res.ClassName != "Object") {
		return res.Description, nil, nil
	}
	return formatResult(val.Result), nil, nil
}

func isIllegalReturn(exc *runtime.ExceptionDetails) bool {
	return strings.Contains(exceptionText(exc), "Illegal return statement")
}

func exceptionText(exc *runtime.ExceptionDetails) string {
	if exc.Exception != nil && exc.Exception.Description != "" {
		return exc.Exception.Description
	}
	if exc.Exception != nil && len(exc.Exception.Value) > 0 {
		return string(exc.Exception.Value)
	}
	return exc.Text
}

func formatResult(res *runtime.RemoteObject) string {
	if res == nil {
		return ""
	}
	switch res.Type {
	case runtime.RemoteObjectTypeUndefined:
		return ""
	case runtime.RemoteObjectTypeString:
		var s string
		if json.Unmarshal(res.Value, &s) == nil {
			return s
		}
	}
	if len(res.Value) > 0 {
		return string(res.Value)
	}
	if res.UnserializableValue != "" {
		return string(res.UnserializableValue)
	}
	return res.Description
}

func loadJS(args []string) (string, error) {
	if len(args) == 0 || args[0] == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", fmt.Errorf("reading stdin: %w", err)
		}
		return string(data), nil
	}
	arg := args[0]
	if info, err := os.Stat(arg); err == nil && !info.IsDir() {
		data, err := os.ReadFile(arg)
		if err != nil {
			return "", fmt.Errorf("reading file %s: %w", arg, err)
		}
		return string(data), nil
	}
	return arg, nil
}
