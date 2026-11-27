// Package control is the program's interface to its server part: JSON lines on stdin (requests) and stdout (replies
// and events). Nothing else is ever written to stdout.
//
//	request:  {"id":"7","action":"status","input":{…}}
//	reply:    {"id":"7","ok":true,"result":{…}}   or   {"id":"7","ok":false,"error":{"code":"…","message":"…"}}
//	event:    {"event":"status","result":{…}}      (no id)
//
// Requests are handled at the same time (a sign-in that waits for its link does not hold up a status), and each
// reply is one whole line.
package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// MaxLineBytes bounds one request line.
const MaxLineBytes = 1 << 20

// Request is one line on stdin.
type Request struct {
	ID     string          `json:"id"`
	Action string          `json:"action"`
	Input  json.RawMessage `json:"input,omitempty"`
}

// Error is a refusal with a code the server part reads.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Fail returns a refusal with a code.
func Fail(code, message string) error { return &Error{Code: code, Message: message} }

type reply struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  *Error `json:"error,omitempty"`
}

type event struct {
	Event  string `json:"event"`
	Result any    `json:"result,omitempty"`
}

// Handler answers one action.
type Handler func(ctx context.Context, action string, input json.RawMessage) (any, error)

// Channel writes whole JSON lines to stdout, one at a time.
type Channel struct {
	mu  sync.Mutex
	out io.Writer
}

// NewChannel writes to out.
func NewChannel(out io.Writer) *Channel { return &Channel{out: out} }

func (c *Channel) send(value any) {
	line, err := json.Marshal(value)
	if err != nil {
		line, _ = json.Marshal(reply{OK: false, Error: &Error{Code: "INTERNAL", Message: "the answer could not be written"}})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.out.Write(append(line, '\n'))
}

// Event tells the server part that something changed.
func (c *Channel) Event(name string, result any) { c.send(event{Event: name, Result: result}) }

// Serve reads requests until in ends (the server part closed stdin: the program stops) and answers each.
func Serve(ctx context.Context, in io.Reader, channel *Channel, handle Handler) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), MaxLineBytes)
	var pending sync.WaitGroup
	defer pending.Wait()
	for scanner.Scan() {
		var request Request
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil || request.Action == "" {
			channel.send(reply{ID: request.ID, OK: false, Error: &Error{Code: "BAD_REQUEST", Message: "a request is one JSON object with an action"}})
			continue
		}
		pending.Add(1)
		go func(request Request) {
			defer pending.Done()
			// A fault in one action is that action's failure, never the end of the program.
			defer func() {
				if fault := recover(); fault != nil {
					channel.send(reply{ID: request.ID, OK: false, Error: &Error{Code: "INTERNAL", Message: fmt.Sprintf("%s failed inside the program", request.Action)}})
				}
			}()
			result, err := handle(ctx, request.Action, request.Input)
			if err != nil {
				var refusal *Error
				if !errors.As(err, &refusal) {
					refusal = &Error{Code: "FAILED", Message: err.Error()}
				}
				channel.send(reply{ID: request.ID, OK: false, Error: refusal})
				return
			}
			channel.send(reply{ID: request.ID, OK: true, Result: result})
		}(request)
	}
	return scanner.Err()
}
