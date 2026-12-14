package cmd

import (
	"strings"
	"testing"
)

func TestFilterWithContext(t *testing.T) {
	text := "a\nb\nmatch 1\nc\nd\ne\nf\nmatch 2\ng"
	cases := []struct {
		pattern string
		context int
		want    string
	}{
		{"match", 0, "match 1\n--\nmatch 2\n"},
		{"match", 1, "b\nmatch 1\nc\n--\nf\nmatch 2\ng\n"},
		{"match", 2, "a\nb\nmatch 1\nc\nd\ne\nf\nmatch 2\ng\n"},
		{"nothing", 3, ""},
	}
	for _, c := range cases {
		got, err := filterWithContext(text, c.pattern, c.context)
		if err != nil || got != c.want {
			t.Errorf("filterWithContext(%q, %d) = %q, %v, want %q", c.pattern, c.context, got, err, c.want)
		}
	}
	if _, err := filterWithContext(text, "(", 0); err == nil {
		t.Error("an invalid regex was accepted")
	}
}

func TestFilterClipsLongLines(t *testing.T) {
	minified := strings.Repeat("x", 1000) + `<input name="pass">` + strings.Repeat("y", 1000) + "ö"
	got, _ := filterWithContext("short\n"+minified+"\n"+strings.Repeat("z", 1000), "pass", 1)
	parts := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(parts) != 3 || parts[0] != "short" {
		t.Fatalf("lines = %q", parts)
	}
	if !strings.Contains(parts[1], `<input name="pass">`) || len(parts[1]) > 2*snippetRadius+40 {
		t.Errorf("match line = %q", parts[1])
	}
	if !strings.HasSuffix(parts[2], "…") || len(parts[2]) > longLine {
		t.Errorf("context line has %d bytes", len(parts[2]))
	}

	many := strings.Repeat("a", 300) + strings.Repeat("pass"+strings.Repeat("b", 300), 15)
	got, _ = filterWithContext(many, "pass", 0)
	if !strings.Contains(got, "(5 more matches on this line)") {
		t.Errorf("many matches = %q", got)
	}

	huge := strings.Repeat("match "+strings.Repeat("c", 300)+"\n", 200)
	got, _ = filterWithContext(huge, "match", 0)
	if len(got) > filterOutputCap+200 || !strings.Contains(got, "cut off after 20 KB") {
		t.Errorf("huge output has %d bytes", len(got))
	}
}
