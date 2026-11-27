package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewID(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		id := NewID()
		if !ValidID(id) || seen[id] {
			t.Fatalf("bad or repeated id %q", id)
		}
		seen[id] = true
	}
	for _, bad := range []string{"", "019a8e3c-5b7d-4f21-9c4e-2d61a0b3f8e5", "019A8E3C-5B7D-7F21-9C4E-2D61A0B3F8E5", "019a8e3c-5b7d-7f21-1c4e-2d61a0b3f8e5"} {
		if ValidID(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestValidate(t *testing.T) {
	base := func() Request {
		return Request{ID: NewID(), Kind: KindExec, Description: "d", Argv: []string{"ls"}}
	}
	cases := []struct {
		mutate func(*Request)
		want   string
	}{
		{func(r *Request) { r.Description = " " }, "description"},
		{func(r *Request) { r.Kind = "sh" }, "kind"},
		{func(r *Request) { r.Script = "ls" }, "not script"},
		{func(r *Request) { r.Argv = []string{"a\x00b"} }, "NUL"},
		{func(r *Request) { r.Kind, r.Argv, r.Script = KindBash, nil, "" }, "needs a script"},
		{func(r *Request) { r.AuxFiles = []AuxFile{{Name: "../x"}} }, "must not contain"},
		{func(r *Request) { r.AuxFiles = []AuxFile{{Name: ".."}} }, "not a file name"},
		{func(r *Request) { r.AuxFiles = []AuxFile{{Name: "script.py"}} }, "reserved"},
		{func(r *Request) { r.AuxFiles = []AuxFile{{Name: "a"}, {Name: "a"}} }, "twice"},
		{func(r *Request) { r.TimeoutSec = -1 }, "negative"},
	}
	for _, tc := range cases {
		r := base()
		tc.mutate(&r)
		if err := r.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want error with %q, got %v", tc.want, err)
		}
	}
	r := base()
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeIsStrict(t *testing.T) {
	if _, err := Decode([]byte(`{"id":"x","kind":"exec","env":{"A":"1"}}`)); err == nil {
		t.Error("accepted an unknown field")
	}
	if _, err := Decode([]byte(`{"id":"x"} {"id":"y"}`)); err == nil {
		t.Error("accepted trailing data")
	}
}

func TestRetcodeOnTheWire(t *testing.T) {
	zero := 0
	r := Response{ID: "x", Status: StatusCompleted}
	r.SetRetcode(&zero)
	b, _ := json.Marshal(r)
	if !strings.Contains(string(b), `"retcode":0`) {
		t.Errorf("exit 0 is missing: %s", b)
	}
	r.SetRetcode(nil)
	b, _ = json.Marshal(r)
	if !strings.Contains(string(b), `"retcode":null`) {
		t.Errorf("null retcode is missing: %s", b)
	}
	var back Response
	_ = json.Unmarshal(b, &back)
	if _, ok := back.ExitStatus(); ok {
		t.Error("null retcode read as an exit status")
	}
	pending, _ := json.Marshal(Response{ID: "x", Status: StatusPending})
	if strings.Contains(string(pending), "retcode") {
		t.Errorf("pending carries retcode: %s", pending)
	}
}
