package tool

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func collectLines(t *testing.T, cur *lineCursor) ([]string, []bool) {
	t.Helper()
	var lines []string
	var truncs []bool
	for {
		line, trunc, eof, err := cur.next(context.Background())
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		if eof {
			return lines, truncs
		}
		lines = append(lines, line)
		truncs = append(truncs, trunc)
	}
}

func TestLineCursorNormalLines(t *testing.T) {
	cur := newLineCursor(strings.NewReader("a\nb\nc\n"), 100)
	got, truncs := collectLines(t, cur)
	if want := []string{"a", "b", "c"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
	for i, tr := range truncs {
		if tr {
			t.Errorf("line %d unexpectedly truncated", i)
		}
	}
}

func TestLineCursorLastLineWithoutNewline(t *testing.T) {
	cur := newLineCursor(strings.NewReader("a\nlast"), 100)
	got, _ := collectLines(t, cur)
	if want := []string{"a", "last"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

func TestLineCursorKeepsCarriageReturn(t *testing.T) {
	cur := newLineCursor(strings.NewReader("one\r\ntwo\r\n"), 100)
	got, _ := collectLines(t, cur)
	if want := []string{"one\r", "two\r"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

func TestLineCursorEmptyAndBlankInput(t *testing.T) {
	cur := newLineCursor(strings.NewReader(""), 100)
	got, _ := collectLines(t, cur)
	if len(got) != 0 {
		t.Fatalf("empty input produced %q", got)
	}
	cur = newLineCursor(strings.NewReader("\n"), 100)
	got, _ = collectLines(t, cur)
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("blank line input produced %q, want one empty line", got)
	}
}

func TestLineCursorTruncatesLongLineAndDiscardsRemainder(t *testing.T) {
	long := strings.Repeat("x", 5000)
	cur := newLineCursor(strings.NewReader(long+"\nafter\n"), 100)
	line, trunc, eof, err := cur.next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if eof || !trunc {
		t.Fatalf("long line: eof=%v trunc=%v", eof, trunc)
	}
	if len(line) != 100 || line != strings.Repeat("x", 100) {
		t.Fatalf("long line cut to %d bytes, want 100", len(line))
	}
	line, trunc, eof, err = cur.next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if eof || trunc || line != "after" {
		t.Fatalf("line after long line = %q (trunc=%v eof=%v), want \"after\"", line, trunc, eof)
	}
	_, _, eof, err = cur.next(context.Background())
	if err != nil || !eof {
		t.Fatalf("expected eof, got eof=%v err=%v", eof, err)
	}
}

func TestLineCursorLongLineAtEOF(t *testing.T) {
	cur := newLineCursor(strings.NewReader(strings.Repeat("y", 500)), 50)
	line, trunc, eof, err := cur.next(context.Background())
	if err != nil || eof || !trunc || len(line) != 50 {
		t.Fatalf("long EOF line: len=%d trunc=%v eof=%v err=%v", len(line), trunc, eof, err)
	}
	_, _, eof, err = cur.next(context.Background())
	if err != nil || !eof {
		t.Fatalf("expected eof after long EOF line, got eof=%v err=%v", eof, err)
	}
}

func TestLineCursorUTF8Boundary(t *testing.T) {
	// "ab日月\n": 日 is bytes [2,5), so cutting at 4 must back off to "ab".
	cur := newLineCursor(strings.NewReader("ab日月\n"), 4)
	line, trunc, eof, err := cur.next(context.Background())
	if err != nil || eof || !trunc {
		t.Fatalf("line=%q trunc=%v eof=%v err=%v", line, trunc, eof, err)
	}
	if line != "ab" {
		t.Fatalf("cut line = %q, want %q", line, "ab")
	}
	if !utf8.ValidString(line) {
		t.Fatalf("cut line is not valid UTF-8: %q", line)
	}
	cur = newLineCursor(strings.NewReader("ab日月\n"), 5)
	line, trunc, _, err = cur.next(context.Background())
	if err != nil || !trunc {
		t.Fatalf("aligned line=%q trunc=%v err=%v", line, trunc, err)
	}
	if line != "ab日" {
		t.Fatalf("aligned cut = %q, want %q", line, "ab日")
	}
}

func TestLineCursorPreCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cur := newLineCursor(strings.NewReader("a\nb\n"), 10)
	_, _, _, err := cur.next(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// cancelReader cancels the context once at least at bytes have been read.
type cancelReader struct {
	r      io.Reader
	cancel context.CancelFunc
	chunk  int
	total  int
	at     int
}

func (cr *cancelReader) Read(p []byte) (int, error) {
	if len(p) > cr.chunk {
		p = p[:cr.chunk]
	}
	n, err := cr.r.Read(p)
	cr.total += n
	if cr.cancel != nil && cr.total >= cr.at {
		cr.cancel()
		cr.cancel = nil
	}
	return n, err
}

func TestLineCursorCancelsDuringLongLineDiscard(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &cancelReader{r: strings.NewReader(strings.Repeat("a", 5000) + "\n"), cancel: cancel, chunk: 40, at: 120}
	cur := newLineCursor(src, 100)
	_, _, _, err := cur.next(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestTruncateUTF8(t *testing.T) {
	cases := []struct {
		in     string
		max    int
		want   string
		cutted bool
	}{
		{"abc", 10, "abc", false},
		{"abc", 3, "abc", false},
		{"abcdef", 3, "abc", true},
		{"a日b", 1, "a", true},
		{"a日b", 2, "a", true},
		{"a日b", 3, "a", true},
		{"a日b", 4, "a日", true},
		{"a日b", 5, "a日b", false},
	}
	for _, c := range cases {
		got, cut := truncateUTF8(c.in, c.max)
		if got != c.want || cut != c.cutted {
			t.Errorf("truncateUTF8(%q, %d) = (%q, %v), want (%q, %v)", c.in, c.max, got, cut, c.want, c.cutted)
		}
		if !utf8.ValidString(got) {
			t.Errorf("truncateUTF8(%q, %d) produced invalid UTF-8", c.in, c.max)
		}
	}
}

func TestLineCursorMatchStreamsWholeLongLine(t *testing.T) {
	re := regexp.MustCompile("tail")
	long := strings.Repeat("a", 5000) + "tail"
	cur := newLineCursor(strings.NewReader(long+"\nplain\n"), 10)

	line, trunc, matched, eof, err := cur.nextWithMatch(context.Background(), re)
	if err != nil || eof || !trunc || !matched {
		t.Fatalf("long line: line=%q trunc=%v matched=%v eof=%v err=%v", line, trunc, matched, eof, err)
	}
	if line != strings.Repeat("a", 10) {
		t.Fatalf("long line display = %q, want 10 a's", line)
	}

	line, trunc, matched, eof, err = cur.nextWithMatch(context.Background(), re)
	if err != nil || eof || trunc || matched || line != "plain" {
		t.Fatalf("next line: line=%q trunc=%v matched=%v eof=%v err=%v", line, trunc, matched, eof, err)
	}
	_, _, _, eof, err = cur.nextWithMatch(context.Background(), re)
	if err != nil || !eof {
		t.Fatalf("expected eof, got eof=%v err=%v", eof, err)
	}
}

func TestLineCursorMatchEarlyMatchStaysAligned(t *testing.T) {
	re := regexp.MustCompile("^hit")
	long := "hit" + strings.Repeat("z", 5000)
	cur := newLineCursor(strings.NewReader(long+"\nafter hit\n"), 10)

	line, trunc, matched, eof, err := cur.nextWithMatch(context.Background(), re)
	if err != nil || eof || !trunc || !matched || line != "hitzzzzzzz" {
		t.Fatalf("first line: line=%q trunc=%v matched=%v eof=%v err=%v", line, trunc, matched, eof, err)
	}
	line, trunc, matched, eof, err = cur.nextWithMatch(context.Background(), re)
	if err != nil || eof || trunc || matched || line != "after hit" {
		t.Fatalf("second line: line=%q trunc=%v matched=%v eof=%v err=%v", line, trunc, matched, eof, err)
	}
}

func TestLineCursorMatchParityWithMatchString(t *testing.T) {
	long := strings.Repeat("a", 20) + "tail"
	crLine := strings.Repeat("x", 20) + "end\r"
	invalid := string(append(bytes.Repeat([]byte{0xe2, 0x82, 0xff}, 10), []byte("ab")...))
	cases := []struct {
		name string
		line string
		max  int
		pat  string
	}{
		{"anchored", long, 10, "^a{20}tail$"},
		{"prefix-end-anchor", long, 10, "^a{10}$"},
		{"span", long, 10, "a{20}tail"},
		{"tail", long, 10, "tail"},
		{"cr-kept", crLine, 10, "end\r$"},
		{"cr-not-stripped", crLine, 10, "end$"},
		{"invalid-rune", invalid, 10, "\uFFFD+"},
		{"invalid-ascii", invalid, 10, "ab$"},
		{"invalid-dot", invalid, 10, "(?s)^.{5}$"},
	}
	for _, c := range cases {
		re := regexp.MustCompile(c.pat)
		wantMatch := re.MatchString(c.line)
		cur := newLineCursor(strings.NewReader(c.line+"\n"), c.max)
		line, trunc, matched, eof, err := cur.nextWithMatch(context.Background(), re)
		if err != nil || eof {
			t.Fatalf("%s: eof=%v err=%v", c.name, eof, err)
		}
		if matched != wantMatch {
			t.Errorf("%s: matched=%v, want MatchString=%v", c.name, matched, wantMatch)
		}
		wantLine, wantTrunc := truncateUTF8(c.line, c.max)
		if line != wantLine || trunc != wantTrunc {
			t.Errorf("%s: line=(%q,%v), want (%q,%v)", c.name, line, trunc, wantLine, wantTrunc)
		}
	}
}

func TestLineCursorMatchPreCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cur := newLineCursor(strings.NewReader(strings.Repeat("a", 100)+"\n"), 10)
	_, _, _, _, err := cur.nextWithMatch(ctx, regexp.MustCompile("a"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestLineCursorMatchCancelsDuringLongLine(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &cancelReader{r: strings.NewReader(strings.Repeat("a", 50000)), cancel: cancel, chunk: 40, at: 8000}
	cur := newLineCursor(src, 100)
	_, _, _, _, err := cur.nextWithMatch(ctx, regexp.MustCompile("zzz"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
