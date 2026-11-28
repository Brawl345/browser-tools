package cmd

import (
	"testing"

	"github.com/chromedp/cdproto/runtime"
)

func TestFormatResult(t *testing.T) {
	cases := []struct {
		name string
		obj  *runtime.RemoteObject
		want string
	}{
		{"nil", nil, ""},
		{"undefined", &runtime.RemoteObject{Type: runtime.RemoteObjectTypeUndefined}, ""},
		{"string unquoted", &runtime.RemoteObject{Type: runtime.RemoteObjectTypeString, Value: []byte(`"a \"b\""`)}, `a "b"`},
		{"number", &runtime.RemoteObject{Type: runtime.RemoteObjectTypeNumber, Value: []byte(`2`)}, "2"},
		{"object as JSON", &runtime.RemoteObject{Type: runtime.RemoteObjectTypeObject, Value: []byte(`{"a":[1,2]}`)}, `{"a":[1,2]}`},
		{"null", &runtime.RemoteObject{Type: runtime.RemoteObjectTypeObject, Subtype: runtime.RemoteObjectSubtypeNull, Value: []byte(`null`)}, "null"},
		{"unserializable", &runtime.RemoteObject{Type: runtime.RemoteObjectTypeNumber, UnserializableValue: "Infinity"}, "Infinity"},
		{"node description", &runtime.RemoteObject{Type: runtime.RemoteObjectTypeObject, Subtype: runtime.RemoteObjectSubtypeNode, Description: "h1.title"}, "h1.title"},
	}
	for _, c := range cases {
		if got := formatResult(c.obj); got != c.want {
			t.Errorf("%s: formatResult = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestIsIllegalReturn(t *testing.T) {
	exc := &runtime.ExceptionDetails{
		Text:      "Uncaught",
		Exception: &runtime.RemoteObject{Description: "SyntaxError: Illegal return statement"},
	}
	if !isIllegalReturn(exc) {
		t.Error("an illegal return was not recognised")
	}
	other := &runtime.ExceptionDetails{Exception: &runtime.RemoteObject{Description: "Error: boom"}}
	if isIllegalReturn(other) {
		t.Error("a plain error counted as an illegal return")
	}
}
