package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

// ws post and ws push ask the user about each thing before it goes out.
// At a terminal the answer is a key. From the phone there is no terminal:
// the phone's page runs the command once to learn what it would ask, shows
// each question with what stands above it, and runs it again with the one
// answer the user gave there. Whatever is not answered is answered no.
//
// A question is named by what it is about (the text of a reply, the tree
// of a commit), so an answer given to one thing cannot land on another
// that took its place in between.

// script answers a command's questions in place of a terminal.
type script struct {
	mark    string            // what the questions are marked with in the output, known only to who runs it
	answers map[string]string // by question; each is given once
	// dry is a run with no answer: it only shows what would be asked, and
	// must leave everything as it found it.
	dry bool
}

// choice is one answer a question takes, and what it does in a few words.
type choice struct{ A, Label string }

// ask marks a question in the output and gives the answer to it, "n" when
// there is none.
func (s *script) ask(out io.Writer, id string, choices ...choice) string {
	var cs []string
	for _, c := range choices {
		cs = append(cs, c.A+"="+strings.NewReplacer(";", ",", "\t", " ", "\n", " ").Replace(c.Label))
	}
	fmt.Fprintf(out, "\n\x1e%s\t%s\t%s\x1e\n", s.mark, id, strings.Join(cs, ";"))
	a := s.answers[id]
	delete(s.answers, id)
	if a == "" || !strings.Contains(";"+strings.Join(cs, ";"), ";"+a+"=") {
		return "n"
	}
	return a
}

// askID names a question by what it is about.
func askID(kind string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return kind + "-" + hex.EncodeToString(sum[:10])
}

var scriptMark = regexp.MustCompile(`^[A-Za-z0-9]{16,64}$`)

// scriptFlags are how the phone's page runs a command that asks: hidden,
// since at a terminal the questions are asked.
func scriptFlags(c *cobra.Command) {
	c.Flags().String("script", "", "answer the questions from --answer and mark them with this, in place of asking")
	c.Flags().StringArray("answer", nil, "question=answer, with --script")
	_ = c.Flags().MarkHidden("script")
	_ = c.Flags().MarkHidden("answer")
}

func scriptOf(c *cobra.Command) (*script, error) {
	mark, _ := c.Flags().GetString("script")
	if mark == "" {
		return nil, nil
	}
	if !scriptMark.MatchString(mark) {
		return nil, fmt.Errorf("--script takes a mark of letters and digits")
	}
	s := &script{mark: mark, answers: map[string]string{}}
	given, _ := c.Flags().GetStringArray("answer")
	for _, g := range given {
		id, a, ok := strings.Cut(g, "=")
		if !ok || id == "" || a == "" {
			return nil, fmt.Errorf("--answer takes question=answer")
		}
		s.answers[id] = a
	}
	s.dry = len(s.answers) == 0
	return s, nil
}

// asked is one question of a command's scripted output: what stood above
// it, and the answers it takes.
type asked struct {
	ID      string
	Text    string
	Choices []choice
}

// readScript splits a scripted command's output at its questions. rest is
// what came after the last one.
func readScript(mark, out string) (qs []asked, rest string) {
	var text []string
	for _, line := range strings.Split(out, "\n") {
		inner, ok := strings.CutPrefix(line, "\x1e"+mark+"\t")
		if !ok || !strings.HasSuffix(inner, "\x1e") {
			text = append(text, line)
			continue
		}
		id, cs, _ := strings.Cut(strings.TrimSuffix(inner, "\x1e"), "\t")
		q := asked{ID: id, Text: strings.Trim(strings.Join(text, "\n"), "\n")}
		for _, c := range strings.Split(cs, ";") {
			if a, label, ok := strings.Cut(c, "="); ok {
				q.Choices = append(q.Choices, choice{a, label})
			}
		}
		qs, text = append(qs, q), nil
	}
	return qs, strings.Trim(strings.Join(text, "\n"), "\n")
}

// readOwn reads a file a session wrote, as what it is: a link is not
// followed and a pipe is not waited on, so what is shown and posted is
// the session's own text and nothing it points to. At most max bytes.
func readOwn(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a plain file", filepath.Base(path))
	}
	return io.ReadAll(io.LimitReader(f, max))
}

// realDir reports whether a path is a folder itself, and no link to one.
func realDir(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir()
}

// draftMax is how much is read of a file of drafts or of a staged review.
const draftMax = 1 << 20
