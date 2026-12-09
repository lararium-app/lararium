package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

type fakeDevices struct {
	calls []string
	reply map[string]string
	err   map[string]error
}

func (f *fakeDevices) call(args string) ([]byte, error) {
	f.calls = append(f.calls, args)
	if e := f.err[args]; e != nil {
		return nil, e
	}
	return []byte(f.reply[args]), nil
}

const twoDevices = `{"devices":[` +
	`{"device_id":"phone-a","display_name":"Phone A","state":"connected","last_seen":"2026-12-09T13:51:53Z","registered_at":"2026-12-08T12:11:18Z"},` +
	`{"device_id":"phone-b","display_name":"Phone B","state":"offline","last_seen":null,"registered_at":"2026-12-09T13:50:00Z"}]}`

const forgotTwo = `{"forgotten":[` +
	`{"device_id":"phone-a","display_name":"Phone A","tokens_revoked":1,"sessions_closed":1},` +
	`{"device_id":"phone-b","display_name":"Phone B","tokens_revoked":1,"sessions_closed":0}],"orphan_tokens_revoked":2}`

func runDevicesCLI(f *fakeDevices, stdin string, interactive bool, args ...string) (code int, out, errOut string) {
	var o, e bytes.Buffer
	code = runDevices(args, f.call, strings.NewReader(stdin), &o, &e, interactive)
	return code, o.String(), e.String()
}

func forgetAllCalled(f *fakeDevices) bool {
	for _, c := range f.calls {
		if c == "forget-all" {
			return true
		}
	}
	return false
}

func TestDevices_ListTable(t *testing.T) {
	f := &fakeDevices{reply: map[string]string{"list": twoDevices}}
	code, out, _ := runDevicesCLI(f, "", false, "list")
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	for _, want := range []string{"ID", "phone-a", "Phone B", "connected", "2026-12-09T13:51:53Z"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list output missing %q:\n%s", want, out)
		}
	}
}

func TestDevices_ListEmptyAndJSON(t *testing.T) {
	f := &fakeDevices{reply: map[string]string{"list": `{"devices":[]}`}}
	if _, out, _ := runDevicesCLI(f, "", false, "list"); !strings.Contains(out, "no paired devices") {
		t.Fatalf("empty list output = %q", out)
	}
	f = &fakeDevices{reply: map[string]string{"list": twoDevices}}
	if _, out, _ := runDevicesCLI(f, "", false, "list", "--json"); strings.TrimSpace(out) != twoDevices {
		t.Fatalf("--json output not passed through verbatim: %q", out)
	}
}

func TestDevices_ForgetOne(t *testing.T) {
	f := &fakeDevices{reply: map[string]string{"forget phone-a": `{"forgotten":[{"device_id":"phone-a","display_name":"Phone A","tokens_revoked":1,"sessions_closed":2}]}`}}
	code, out, _ := runDevicesCLI(f, "", false, "forget", "phone-a")
	if code != 0 || !strings.Contains(out, "forgot phone-a (Phone A): revoked 1 credential(s), closed 2 live session(s)") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	if len(f.calls) != 1 || f.calls[0] != "forget phone-a" {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestDevices_ForgetOneUnknownIsAFailure(t *testing.T) {
	f := &fakeDevices{err: map[string]error{"forget nope": errors.New("no such device")}}
	code, _, errOut := runDevicesCLI(f, "", false, "forget", "nope")
	if code != 1 || !strings.Contains(errOut, "no such device") {
		t.Fatalf("code=%d err=%q", code, errOut)
	}
}

func TestDevices_ForgetAll_RequiresTheTypedPhrase(t *testing.T) {
	for _, in := range []string{"", "\n", "yes\n", "forget\n", "FORGET ALL please\n"} {
		f := &fakeDevices{reply: map[string]string{"list": twoDevices, "forget-all": forgotTwo}}
		code, out, errOut := runDevicesCLI(f, in, true, "forget", "--all")
		if code != 1 || !strings.Contains(errOut, "nothing was removed") {
			t.Fatalf("input %q: code=%d err=%q", in, code, errOut)
		}
		if forgetAllCalled(f) {
			t.Fatalf("input %q: forget-all was sent without the confirmation phrase", in)
		}
		if !strings.Contains(out, "phone-a") || !strings.Contains(out, "phone-b") {
			t.Fatalf("input %q: the devices about to be removed were not listed:\n%s", in, out)
		}
	}
}

func TestDevices_ForgetAll_ProceedsOnThePhrase(t *testing.T) {
	f := &fakeDevices{reply: map[string]string{"list": twoDevices, "forget-all": forgotTwo}}
	code, out, _ := runDevicesCLI(f, "forget all\n", true, "forget", "--all")
	if code != 0 || !forgetAllCalled(f) {
		t.Fatalf("code=%d calls=%v", code, f.calls)
	}
	for _, want := range []string{"forgot phone-a", "forgot phone-b", "revoked 2 leftover device credential(s)", "hearthd token create"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestDevices_ForgetAll_NonInteractiveNeedsYes(t *testing.T) {
	f := &fakeDevices{reply: map[string]string{"list": twoDevices, "forget-all": forgotTwo}}
	code, _, errOut := runDevicesCLI(f, "forget all\n", false, "forget", "--all")
	if code != 2 || !strings.Contains(errOut, "--yes") || forgetAllCalled(f) {
		t.Fatalf("non-interactive without --yes: code=%d err=%q calls=%v", code, errOut, f.calls)
	}
	f = &fakeDevices{reply: map[string]string{"list": twoDevices, "forget-all": forgotTwo}}
	if code, _, _ := runDevicesCLI(f, "", false, "forget", "--all", "--yes"); code != 0 || !forgetAllCalled(f) {
		t.Fatalf("--yes did not proceed: code=%d calls=%v", code, f.calls)
	}
}

func TestDevices_ForgetAll_NothingPaired(t *testing.T) {
	f := &fakeDevices{reply: map[string]string{"list": `{"devices":[]}`}}
	code, out, _ := runDevicesCLI(f, "", true, "forget", "--all")
	if code != 0 || !strings.Contains(out, "no paired devices") || forgetAllCalled(f) {
		t.Fatalf("code=%d out=%q calls=%v", code, out, f.calls)
	}
}

func TestDevices_ForgetAll_PartialFailureStillReportsWhatWasRemoved(t *testing.T) {
	f := &fakeDevices{
		reply: map[string]string{"list": twoDevices},
		err: map[string]error{"forget-all": errors.New(`phone-b: forget failed: disk full | partial: ` +
			`{"forgotten":[{"device_id":"phone-a","display_name":"Phone A","tokens_revoked":1,"sessions_closed":0}],"orphan_tokens_revoked":0}`)},
	}
	code, out, errOut := runDevicesCLI(f, "", false, "forget", "--all", "--yes")
	if code != 1 || !strings.Contains(errOut, "disk full") || !strings.Contains(out, "forgot phone-a") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestDevices_DaemonDownIsReportedNotHidden(t *testing.T) {
	f := &fakeDevices{err: map[string]error{"list": errors.New("hearthd is not running")}}
	code, _, errOut := runDevicesCLI(f, "", true, "forget", "--all")
	if code != 1 || !strings.Contains(errOut, "not running") || forgetAllCalled(f) {
		t.Fatalf("code=%d err=%q calls=%v", code, errOut, f.calls)
	}
}

func TestDevices_UsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"bogus"},
		{"list", "extra"},
		{"forget"},
		{"forget", "a", "b"},
		{"forget", "--all", "phone-a"},
		{"forget", "phone-a", "--yes"},
		{"forget", "--nope"},
	} {
		f := &fakeDevices{}
		code, _, errOut := runDevicesCLI(f, "", true, args...)
		if code != 2 || !strings.Contains(errOut, "usage:") || len(f.calls) != 0 {
			t.Fatalf("args %v: code=%d err=%q calls=%v", args, code, errOut, f.calls)
		}
	}
}

func TestDevices_ForgetRejectsWhitespaceInID(t *testing.T) {
	f := &fakeDevices{}
	if code, _, _ := runDevicesCLI(f, "", false, "forget", "a b\tc"); code != 2 || len(f.calls) != 0 {
		t.Fatalf("code=%d calls=%v", code, f.calls)
	}
}
