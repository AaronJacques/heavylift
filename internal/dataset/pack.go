package dataset

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Files travel in packs, so thousands of small ones cost no round trip
// each, and a large one goes in pieces that needn't be sent twice:
//
//	takt-data-pack 1
//	<sha256> <size of the whole file> <offset> <length>
//	<length bytes>
//	...
//	end
const packHeader = "takt-data-pack 1\n"

// MaxPackFiles is the most files, or pieces of one, a pack may hold.
const MaxPackFiles = 2000

// MaxPackBytes is the most a pack may hold of files; tests change it.
var MaxPackBytes int64 = 64 << 20

// PackWriter writes a pack.
type PackWriter struct{ w *bufio.Writer }

func NewPackWriter(w io.Writer) *PackWriter {
	b := bufio.NewWriterSize(w, 64<<10)
	_, _ = b.WriteString(packHeader) // an error stays until Close
	return &PackWriter{w: b}
}

// Add puts length bytes of the file sha, which is size bytes long, into the
// pack: those from offset on, which content gives.
func (p *PackWriter) Add(sha string, size, offset, length int64, content io.Reader) error {
	if _, err := fmt.Fprintf(p.w, "%s %d %d %d\n", sha, size, offset, length); err != nil {
		return err
	}
	_, err := io.CopyN(p.w, content, length)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// Close ends the pack; without it the pack counts as cut off.
func (p *PackWriter) Close() error {
	if _, err := p.w.WriteString("end\n"); err != nil {
		return err
	}
	return p.w.Flush()
}

type piece struct {
	sha                  string
	size, offset, length int64
}

func (p piece) whole() bool { return p.length == p.size }

var errPack = errors.New("a damaged pack of data files")

// readPack hands each piece of a pack to take, which must read all of it.
func readPack(r io.Reader, take func(piece, io.Reader) error) error {
	b := bufio.NewReaderSize(r, 64<<10)
	line := func() (string, error) {
		s, err := b.ReadSlice('\n')
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return string(s), err
	}
	if head, err := line(); err != nil {
		return fmt.Errorf("%w: %w", errPack, err)
	} else if head != packHeader {
		return errPack
	}
	var total int64
	for n := 0; ; n++ {
		head, err := line()
		if err != nil {
			return fmt.Errorf("%w: %w", errPack, err)
		}
		if head == "end\n" {
			if _, err := b.ReadByte(); !errors.Is(err, io.EOF) {
				return errPack
			}
			return nil
		}
		p, err := parsePiece(strings.TrimSuffix(head, "\n"))
		if err != nil {
			return err
		}
		if total += p.length; total > MaxPackBytes || n >= MaxPackFiles {
			return fmt.Errorf("%w: over %d bytes or %d files", errPack, MaxPackBytes, MaxPackFiles)
		}
		content := &io.LimitedReader{R: b, N: p.length}
		if err := take(p, content); err != nil {
			return err
		}
		if content.N > 0 {
			return fmt.Errorf("%w: %w", errPack, io.ErrUnexpectedEOF)
		}
	}
}

func parsePiece(line string) (piece, error) {
	fields := strings.Split(line, " ")
	if len(fields) != 4 || !validSHA(fields[0]) {
		return piece{}, errPack
	}
	p := piece{sha: fields[0]}
	for i, to := range []*int64{&p.size, &p.offset, &p.length} {
		n, err := parseSize(fields[i+1])
		if err != nil {
			return piece{}, errPack
		}
		*to = n
	}
	// An empty file is never sent, and nothing reaches past a file's end.
	if p.length == 0 || p.length > MaxPackBytes || p.length > p.size || p.offset > p.size-p.length {
		return piece{}, errPack
	}
	return p, nil
}
