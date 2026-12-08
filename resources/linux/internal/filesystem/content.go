package filesystem

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

// Content accepts DSC's secureString stdin representation as well as a plain string.
type Content string

func (c *Content) UnmarshalJSON(data []byte) error {
	var plain *string
	if err := json.Unmarshal(data, &plain); err == nil && plain != nil {
		*c = Content(*plain)
		return nil
	}
	var wrapper map[string]*string
	if err := json.Unmarshal(data, &wrapper); err == nil && len(wrapper) == 1 && wrapper["secureString"] != nil {
		*c = Content(*wrapper["secureString"])
		return nil
	}
	return errors.New("expected a string or a DSC secureString")
}

type payload struct {
	data []byte
	file *os.File
}

// Validate combinations here because DSC schema errors on a whole object can
// include the write-only values in their diagnostic.
func (d Desired) validateContent(directory bool) error {
	count := 0
	for _, present := range []bool{d.Content != nil, d.ContentBase64 != nil, d.SourcePath != nil} {
		if present {
			count++
		}
	}
	if directory && count != 0 {
		return errors.New("directories do not accept content properties")
	}
	if count > 1 {
		return errors.New("content, contentBase64, and sourcePath are mutually exclusive")
	}
	return nil
}

func (d Desired) content() (payload, string, error) {
	switch {
	case d.Content != nil:
		return payload{data: []byte(*d.Content)}, "content", nil
	case d.ContentBase64 != nil:
		data, err := base64.StdEncoding.DecodeString(string(*d.ContentBase64))
		if err != nil {
			return payload{}, "", errors.New("contentBase64 must be valid standard base64")
		}
		return payload{data: data}, "contentBase64", nil
	case d.SourcePath != nil:
		parent, name, err := openParent(*d.SourcePath)
		if err != nil {
			return payload{}, "", errors.New("sourcePath parent is invalid or inaccessible")
		}
		if parent >= 0 {
			defer unix.Close(parent)
		}
		fd, _, err := openEntry(parent, name, false)
		if err != nil || fd < 0 {
			return payload{}, "", errors.New("sourcePath must identify an accessible regular file with one link")
		}
		defer unix.Close(fd)
		file, err := os.Open(fdPath(fd))
		if err != nil {
			return payload{}, "", fsError("read sourcePath", err)
		}
		return payload{file: file}, "sourcePath", nil
	}
	return payload{}, "", nil
}

func (p payload) reader() io.Reader {
	if p.file != nil {
		return io.NewSectionReader(p.file, 0, math.MaxInt64)
	}
	return bytes.NewReader(p.data)
}

func (p payload) matches(file *os.File) (bool, error) {
	desired := p.reader()
	actual := io.NewSectionReader(file, 0, math.MaxInt64)
	var want, got [32 * 1024]byte
	for {
		n, wantErr := io.ReadFull(desired, want[:])
		m, gotErr := io.ReadFull(actual, got[:])
		if wantErr != nil && wantErr != io.EOF && wantErr != io.ErrUnexpectedEOF {
			return false, fsError("read desired content", wantErr)
		}
		if gotErr != nil && gotErr != io.EOF && gotErr != io.ErrUnexpectedEOF {
			return false, fsError("read file content", gotErr)
		}
		if n != m || !bytes.Equal(want[:n], got[:m]) {
			return false, nil
		}
		if wantErr != nil {
			return true, nil
		}
	}
}
