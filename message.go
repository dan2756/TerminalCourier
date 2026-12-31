package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// Message is what gets delivered to a notification service.
type Message struct {
	Title    string
	Body     string
	Priority Priority
}

// Priority is how urgently a message should be delivered. Each sink maps
// it onto whatever its service supports.
type Priority int

const (
	Low    Priority = -1
	Normal Priority = 0
	High   Priority = 1
)

func parsePriority(s string) (Priority, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "low":
		return Low, nil
	case "", "normal":
		return Normal, nil
	case "high":
		return High, nil
	}
	return Normal, fmt.Errorf("invalid priority %q (want low, normal or high)", s)
}

// maxStdin is how much of stdin is kept for the message: well over the
// largest service limit (Slack's 40,000 characters, at up to 4 bytes
// each), so cutting there doesn't change what gets sent.
const maxStdin = 256 << 10

// readMessage returns the message to send: the arguments joined with
// spaces, or what is on stdin when there are no arguments. Only the first
// maxStdin bytes of stdin are kept, with an ellipsis if there was more.
//
// With tee set, stdin is copied to it unchanged as it arrives, and read to
// the end even when the message comes from the arguments, so that notify
// fires once the command feeding the pipe is done.
func readMessage(args []string, stdin io.Reader, tee io.Writer) (string, error) {
	readStdin := len(args) == 0 || tee != nil
	if readStdin && isTerminal(stdin) {
		if len(args) == 0 {
			return "", errors.New("no message: pass it as arguments or pipe it on stdin")
		}
		readStdin = false // nothing to pass through
	}
	msg := strings.Join(args, " ")
	cut := false
	if readStdin {
		r := stdin
		if tee != nil {
			r = io.TeeReader(stdin, &passThrough{w: tee})
		}
		var err error
		if len(args) == 0 {
			var b []byte
			b, err = io.ReadAll(io.LimitReader(r, maxStdin))
			msg = string(b)
		}
		// Read the rest without keeping it, so that memory use doesn't grow
		// with how much passes through.
		var rest int64
		if err == nil {
			rest, err = io.Copy(io.Discard, r)
		}
		if err != nil {
			return "", fmt.Errorf("reading stdin: %w", err)
		}
		cut = len(args) == 0 && rest > 0
	}
	msg = clean(msg)
	if cut {
		msg += ellipsis
	}
	if msg == "" {
		return "", errors.New("message is empty, nothing to send")
	}
	return msg, nil
}

// clean drops the leading blank lines and trailing whitespace that command
// output usually carries, keeping any indentation, and replaces invalid
// UTF-8 so services don't reject the payload. NUL bytes, as from find
// -print0, are turned into newlines: a desktop notifier can't take them in
// an argument, and gluing the records together would hide where each ended.
// ANSI colour and cursor sequences are removed so a notification of
// coloured make or test output stays readable.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\x00", "\n")
	s = stripANSI(s)
	s = strings.TrimRight(s, " \t\r\n")
	return strings.TrimLeft(s, "\r\n")
}

// stripANSI removes ANSI escape sequences: CSI (colours, cursor motion),
// OSC (window titles), charset selects, and other ESC-prefixed commands.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		i++
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '[': // CSI: ESC [ ... final byte
			i++
			for i < len(s) {
				c := s[i]
				i++
				if c >= 0x40 && c <= 0x7e {
					break
				}
			}
		case ']': // OSC: ESC ] ... BEL or ST
			i++
			for i < len(s) {
				if s[i] == 0x07 {
					i++
					break
				}
				if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		case '(', ')', '*', '+': // charset: ESC ( B
			i++
			if i < len(s) {
				i++
			}
		default:
			i++
		}
	}
	return b.String()
}

// passThrough copies everything to w until a write fails, say because the
// reader at the other end of the pipe exited, and then quietly drops the
// rest. Reading stdin carries on, so the message still gets sent.
type passThrough struct {
	w      io.Writer
	failed bool
}

func (p *passThrough) Write(b []byte) (int, error) {
	if !p.failed {
		if _, err := p.w.Write(b); err != nil {
			p.failed = true
		}
	}
	return len(b), nil
}
