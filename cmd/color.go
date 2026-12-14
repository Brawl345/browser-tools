package cmd

import "os"

var (
	ansiReset  = "\033[0m"
	ansiBold   = "\033[1m"
	ansiDim    = "\033[2m"
	ansiCyan   = "\033[36m"
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
	ansiRed    = "\033[31m"
	ansiBlue   = "\033[34m"
)

func init() {
	if colorOutput() {
		return
	}
	ansiReset, ansiBold, ansiDim, ansiCyan = "", "", "", ""
	ansiGreen, ansiYellow, ansiRed, ansiBlue = "", "", "", ""
}

func colorOutput() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
