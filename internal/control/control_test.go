package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type line map[string]any

func readLines(t *testing.T, r io.Reader, n int) []line {
	t.Helper()
	scanner := bufio.NewScanner(r)
	var lines []line
	for len(lines) < n && scanner.Scan() {
		var l line
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			t.Fatalf("not one JSON object per line: %q", scanner.Text())
		}
		lines = append(lines, l)
	}
	return lines
}

func TestRepliesRefusalsAndBadLines(t *testing.T) {
	in := strings.NewReader(strings.Join([]string{
		`{"id":"1","action":"echo","input":{"x":1}}`,
		`not json`,
		`{"id":"2","action":"refuse"}`,
		`{"id":"3","action":"fail"}`,
		`{"id":"4"}`,
	}, "\n") + "\n")
	outR, outW := io.Pipe()
	channel := NewChannel(outW)
	handle := func(_ context.Context, action string, input json.RawMessage) (any, error) {
		switch action {
		case "echo":
			return json.RawMessage(input), nil
		case "refuse":
			return nil, Fail("NOT_NOW", "not now")
		default:
			return nil, errors.New("broke")
		}
	}
	go func() { _ = Serve(context.Background(), in, channel, handle); outW.Close() }()
	lines := readLines(t, outR, 5)
	byID := map[string]line{}
	bad := 0
	for _, l := range lines {
		if id, _ := l["id"].(string); id != "" {
			byID[id] = l
		} else {
			bad++
		}
	}
	if byID["1"]["ok"] != true || byID["1"]["result"].(map[string]any)["x"] != float64(1) {
		t.Fatalf("echo: %v", byID["1"])
	}
	if e := byID["2"]["error"].(map[string]any); byID["2"]["ok"] != false || e["code"] != "NOT_NOW" || e["message"] != "not now" {
		t.Fatalf("refusal: %v", byID["2"])
	}
	if e := byID["3"]["error"].(map[string]any); e["code"] != "FAILED" || e["message"] != "broke" {
		t.Fatalf("failure: %v", byID["3"])
	}
	// The two bad lines (not JSON; no action) are answered BAD_REQUEST, the second with its id.
	if byID["4"]["error"].(map[string]any)["code"] != "BAD_REQUEST" || bad != 1 {
		t.Fatalf("bad lines: %v, %d without id", byID["4"], bad)
	}
}

func TestASlowActionDoesNotHoldUpOthers(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	release := make(chan struct{})
	handle := func(_ context.Context, action string, _ json.RawMessage) (any, error) {
		if action == "slow" {
			<-release
		}
		return action, nil
	}
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), inR, NewChannel(outW), handle) }()
	go func() {
		_, _ = io.WriteString(inW, `{"id":"s","action":"slow"}`+"\n"+`{"id":"f","action":"fast"}`+"\n")
	}()
	scanner := bufio.NewScanner(outR)
	if !scanner.Scan() || !strings.Contains(scanner.Text(), `"id":"f"`) {
		t.Fatalf("the fast reply should come first: %q", scanner.Text())
	}
	close(release)
	if !scanner.Scan() || !strings.Contains(scanner.Text(), `"id":"s"`) {
		t.Fatalf("then the slow one: %q", scanner.Text())
	}
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not end when stdin ended")
	}
}

func TestEventsAreWholeLines(t *testing.T) {
	var out strings.Builder
	channel := NewChannel(&out)
	channel.Event("status", nil)
	channel.Event("ready", map[string]any{"version": "1.0.0"})
	if out.String() != `{"event":"status"}`+"\n"+`{"event":"ready","result":{"version":"1.0.0"}}`+"\n" {
		t.Fatalf("events: %q", out.String())
	}
}

func TestAFaultInOneActionIsItsFailureOnly(t *testing.T) {
	var out strings.Builder
	channel := NewChannel(&out)
	handle := func(_ context.Context, action string, _ json.RawMessage) (any, error) {
		if action == "boom" {
			var nothing *struct{ x int }
			return nothing.x, nil
		}
		return "fine", nil
	}
	err := Serve(context.Background(), strings.NewReader(`{"id":"1","action":"boom"}`+"\n"), channel, handle)
	if err != nil || !strings.Contains(out.String(), `"code":"INTERNAL"`) {
		t.Fatalf("%v %q", err, out.String())
	}
}
