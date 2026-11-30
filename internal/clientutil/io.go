package clientutil

import (
	"bytes"
	"errors"
	"io"
)

var ErrContentTooLarge = errors.New("content exceeds the size limit")

func ReadLimited(reader io.Reader, limit int64) ([]byte, error) {
	var data bytes.Buffer
	if err := CopyLimited(&data, reader, limit); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

// CopyLimited copies reader into writer, refusing more than limit bytes.
func CopyLimited(writer io.Writer, reader io.Reader, limit int64) error {
	copied, err := io.Copy(writer, io.LimitReader(reader, limit+1))
	if err == nil && copied > limit {
		return ErrContentTooLarge
	}
	return err
}
