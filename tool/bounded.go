package tool

import (
	"bufio"
	"context"
	"io"
	"os"
	"regexp"
	"unicode/utf8"
)

// Size, line and result bounds shared by the file/search tools.
const (
	maxGrepFileBytes          = 16 << 20
	maxGrepMultilineFileBytes = 4 << 20
	maxGrepLineBytes          = 2000
	maxGrepContextLines       = 10
	maxGrepOutputBytes        = 8 << 20
	maxEditFileBytes          = 32 << 20
	maxGlobResults            = 2000
)

// statRegularFile stats path and reports its size and whether it is a regular file.
func statRegularFile(path string) (size int64, isRegular bool, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false, err
	}
	return info.Size(), info.Mode().IsRegular(), nil
}

// truncateUTF8 cuts s to at most maxBytes without splitting a UTF-8 rune.
func truncateUTF8(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	return cutHead(s, maxBytes), true
}

// lineCursor streams lines from r with bounded memory per line.
type lineCursor struct {
	br           *bufio.Reader
	maxLineBytes int
}

func newLineCursor(r io.Reader, maxLineBytes int) *lineCursor {
	if maxLineBytes < 1 {
		maxLineBytes = 1
	}
	size := maxLineBytes + 1
	if size < 16 {
		size = 16
	}
	return &lineCursor{br: bufio.NewReaderSize(r, size), maxLineBytes: maxLineBytes}
}

// next returns the next line without its trailing newline (a CR is kept). Lines
// longer than maxLineBytes are cut on a UTF-8 boundary and flagged truncated; the
// rest of such a line is discarded without buffering. eof is true only when no
// bytes remain. ctx is checked before and periodically between reads; callers
// reading a potentially blocking source must make it cancellable (close it or
// set a read deadline on cancellation).
func (c *lineCursor) next(ctx context.Context) (line string, truncated, eof bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, false, err
	}
	chunk, rerr := c.br.ReadSlice('\n')
	switch rerr {
	case nil:
		line := string(chunk[:len(chunk)-1])
		if len(line) > c.maxLineBytes {
			line, _ = truncateUTF8(line, c.maxLineBytes)
			return line, true, false, nil
		}
		return line, false, false, nil
	case bufio.ErrBufferFull:
		head := string(chunk)
		// Discard the remainder of this over-long line without buffering it.
		for {
			if err := ctx.Err(); err != nil {
				return "", false, false, err
			}
			_, derr := c.br.ReadSlice('\n')
			if derr == nil || derr == io.EOF {
				if len(head) > c.maxLineBytes {
					head, _ = truncateUTF8(head, c.maxLineBytes)
				}
				return head, true, false, nil
			}
			if derr != bufio.ErrBufferFull {
				return "", false, false, derr
			}
		}
	case io.EOF:
		if len(chunk) == 0 {
			return "", false, true, nil
		}
		line := string(chunk)
		if len(line) > c.maxLineBytes {
			line, _ = truncateUTF8(line, c.maxLineBytes)
			return line, true, false, nil
		}
		return line, false, false, nil
	default:
		return "", false, false, rerr
	}
}

// lineMatchCtxCheckBytes bounds how much line data is processed between
// context checks during streaming regexp matching.
const lineMatchCtxCheckBytes = 4096

// nextWithMatch is like next but also reports whether re matches the entire
// line (without its trailing newline, keeping a CR) even when the line exceeds
// maxLineBytes and is displayed truncated. Over-long lines are streamed through
// re.MatchReader without buffering the remainder; the cursor is left aligned on
// the following line even when the regexp matches early.
func (c *lineCursor) nextWithMatch(ctx context.Context, re *regexp.Regexp) (line string, truncated, matched, eof bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, false, false, err
	}
	chunk, rerr := c.br.ReadSlice('\n')
	switch rerr {
	case nil:
		full := string(chunk[:len(chunk)-1])
		matched = re.MatchString(full)
		if len(full) > c.maxLineBytes {
			line, _ = truncateUTF8(full, c.maxLineBytes)
			return line, true, matched, false, nil
		}
		return full, false, matched, false, nil
	case bufio.ErrBufferFull:
		head := string(chunk)
		lr := &lineRuneReader{cur: c, head: head, ctx: ctx}
		matched = re.MatchReader(lr)
		if derr := lr.drain(); derr != nil {
			return "", false, false, false, derr
		}
		line, _ = truncateUTF8(head, c.maxLineBytes)
		return line, true, matched, false, nil
	case io.EOF:
		if len(chunk) == 0 {
			return "", false, false, true, nil
		}
		full := string(chunk)
		matched = re.MatchString(full)
		if len(full) > c.maxLineBytes {
			line, _ = truncateUTF8(full, c.maxLineBytes)
			return line, true, matched, false, nil
		}
		return full, false, matched, false, nil
	default:
		return "", false, false, false, rerr
	}
}

// lineRuneReader feeds one over-long line to regexp.MatchReader: the bytes
// already read into head followed by bytes from the cursor until the newline
// (exclusive) or EOF. Invalid UTF-8 decodes exactly as regexp does on a string.
type lineRuneReader struct {
	cur     *lineCursor
	head    string
	pos     int
	ctx     context.Context
	look    [utf8.UTFMax]byte
	lookN   int
	atEnd   bool
	checked int
}

func (lr *lineRuneReader) nextByte() (byte, bool, error) {
	if lr.lookN > 0 {
		b := lr.look[0]
		copy(lr.look[:], lr.look[1:lr.lookN])
		lr.lookN--
		return b, true, nil
	}
	if lr.pos < len(lr.head) {
		b := lr.head[lr.pos]
		lr.pos++
		if err := lr.tick(); err != nil {
			return 0, false, err
		}
		return b, true, nil
	}
	if lr.atEnd {
		return 0, false, nil
	}
	if _, err := lr.cur.br.Peek(1); err != nil {
		if err == io.EOF {
			lr.atEnd = true
			return 0, false, nil
		}
		return 0, false, err
	}
	b, err := lr.cur.br.ReadByte()
	if err != nil {
		if err == io.EOF {
			lr.atEnd = true
			return 0, false, nil
		}
		return 0, false, err
	}
	if b == '\n' {
		lr.atEnd = true
		return 0, false, nil
	}
	if err := lr.tick(); err != nil {
		return 0, false, err
	}
	return b, true, nil
}

func (lr *lineRuneReader) tick() error {
	lr.checked++
	if lr.checked < lineMatchCtxCheckBytes {
		return nil
	}
	lr.checked = 0
	return lr.ctx.Err()
}

func (lr *lineRuneReader) ReadRune() (rune, int, error) {
	b, ok, err := lr.nextByte()
	if err != nil {
		return 0, 0, err
	}
	if !ok {
		return 0, 0, io.EOF
	}
	if b < utf8.RuneSelf {
		return rune(b), 1, nil
	}
	var buf [utf8.UTFMax]byte
	buf[0] = b
	n := 1
	for n < utf8.UTFMax && !utf8.FullRune(buf[:n]) {
		nb, nok, nerr := lr.nextByte()
		if nerr != nil {
			return 0, 0, nerr
		}
		if !nok {
			break
		}
		buf[n] = nb
		n++
	}
	r, size := utf8.DecodeRune(buf[:n])
	if size < n {
		put := n - size
		for i := lr.lookN - 1; i >= 0; i-- {
			lr.look[i+put] = lr.look[i]
		}
		copy(lr.look[:put], buf[size:n])
		lr.lookN += put
	}
	return r, size, nil
}

// drain consumes any unconsumed remainder of the current line, including its
// terminating newline, without buffering it.
func (lr *lineRuneReader) drain() error {
	lr.lookN = 0
	lr.pos = len(lr.head)
	for !lr.atEnd {
		if err := lr.ctx.Err(); err != nil {
			return err
		}
		_, err := lr.cur.br.ReadSlice('\n')
		if err == nil || err == io.EOF {
			lr.atEnd = true
			return nil
		}
		if err != bufio.ErrBufferFull {
			return err
		}
	}
	return nil
}

// exitStatusNote annotates a shell exit status with a known signal-derived cause.
func exitStatusNote(code int) string {
	if code == 153 {
		return "file size limit exceeded (SIGXFSZ)"
	}
	return ""
}
