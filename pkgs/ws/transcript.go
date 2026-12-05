package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// message is one text message of a Claude Code conversation.
type message struct {
	Role     string // "user" or "assistant"
	Text     string
	Question string // an AskUserQuestion question the assistant asked
	Answered bool   // something came after the question, so it was answered
	At       time.Time
}

// transcriptPath finds a session's transcript under ~/.claude/projects.
//
// ponytail: transcripts are Claude Code's own files, not a documented
// interface, like the session files. All reads go through this file.
func transcriptPath(projectsDir, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(projectsDir, "*", sessionID+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// lastMessages returns the text messages in the last maxBytes of a
// transcript, oldest first. Transcripts reach many megabytes, so only the
// end is read.
func lastMessages(path string, maxBytes int64) []message {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > maxBytes {
		_, _ = f.Seek(-maxBytes, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	return parseMessages(b)
}

func parseMessages(b []byte) []message {
	var out []message
	for _, line := range strings.Split(string(b), "\n") {
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			IsMeta      bool   `json:"isMeta"`
			Timestamp   string `json:"timestamp"`
			Message     struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		// The first line of a tail read is usually cut; it fails here.
		if json.Unmarshal([]byte(line), &e) != nil || e.IsSidechain || e.IsMeta {
			continue
		}
		if e.Type != "user" && e.Type != "assistant" {
			continue
		}
		// Any later entry, kept below or not (a tool result, a tool call).
		if n := len(out); n > 0 && out[n-1].Question != "" {
			out[n-1].Answered = true
		}
		m := message{Role: e.Type}
		m.At, _ = time.Parse(time.RFC3339Nano, e.Timestamp)

		var text string
		if json.Unmarshal(e.Message.Content, &text) == nil {
			m.Text = text
		} else {
			var blocks []struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Name  string `json:"name"`
				Input struct {
					Questions []struct {
						Question string `json:"question"`
					} `json:"questions"`
				} `json:"input"`
			}
			_ = json.Unmarshal(e.Message.Content, &blocks)
			var parts []string
			for _, bl := range blocks {
				switch {
				case bl.Type == "text":
					parts = append(parts, bl.Text)
				case bl.Type == "tool_use" && bl.Name == "AskUserQuestion" && len(bl.Input.Questions) > 0:
					m.Question = bl.Input.Questions[0].Question
				}
			}
			m.Text = strings.Join(parts, "\n")
		}
		m.Text = strings.TrimSpace(m.Text)
		// Command output and harness notes, not something anyone wrote.
		if m.Role == "user" && strings.HasPrefix(m.Text, "<") {
			continue
		}
		if m.Text != "" || m.Question != "" {
			out = append(out, m)
		}
	}
	return out
}

// moveText says what a session wants from the user, from its last messages:
// the question it asked when waiting, else its last "Next:" line, else the
// last line of its last message.
func moveText(msgs []message, state string) string {
	var last *message
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			last = &msgs[i]
			break
		}
	}
	if state == "waiting" {
		if last != nil && last.Question != "" && !last.Answered {
			return "Answer: " + oneLine(last.Question)
		}
		return "Waiting on a prompt or menu on its screen"
	}
	if last == nil {
		return ""
	}
	lines := strings.Split(last.Text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimLeft(strings.TrimSpace(lines[i]), "*->_ ")
		if len(l) > 5 && strings.EqualFold(l[:5], "next:") {
			return oneLine(strings.Trim(strings.TrimSpace(l[5:]), "*_ "))
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && l != "```" {
			return oneLine(l)
		}
	}
	return ""
}

// oneLine collapses whitespace, for showing text in a single table cell.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// jobNeeds returns what a blocked background session says it needs, from
// ~/.claude/jobs/<id>/state.json.
func jobNeeds(jobsDir, id string) string {
	b, err := os.ReadFile(filepath.Join(jobsDir, id, "state.json"))
	if err != nil {
		return ""
	}
	var s struct {
		Needs    string `json:"needs"`
		NeedsAsk string `json:"needsAsk"`
		Detail   string `json:"detail"`
	}
	_ = json.Unmarshal(b, &s)
	for _, v := range []string{s.NeedsAsk, s.Needs, s.Detail} {
		if v != "" {
			return oneLine(v)
		}
	}
	return ""
}
