package session

import (
	"bufio"
	"errors"
	"io"
	"os"
)

// CopyLines writes the complete lines of from to the new file to, each as
// edit returns it. A half line, which its agent is still writing, is left
// out, and to appears only once it is whole.
func CopyLines(from, to string, edit func(line []byte) []byte) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	partial := to + ".partial"
	out, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = copyLines(in, out, edit)
	if err = errors.Join(err, out.Close()); err == nil {
		err = os.Rename(partial, to)
	}
	if err != nil {
		_ = os.Remove(partial)
	}
	return err
}

func copyLines(in io.Reader, out io.Writer, edit func(line []byte) []byte) error {
	r, w := bufio.NewReaderSize(in, 64<<10), bufio.NewWriter(out)
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return w.Flush()
		}
		if err != nil {
			return err
		}
		if _, err := w.Write(edit(line)); err != nil {
			return err
		}
	}
}
