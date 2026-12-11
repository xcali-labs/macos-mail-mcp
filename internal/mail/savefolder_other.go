//go:build !darwin && !linux

package mail

import (
	"errors"
	"os"
)

type saveFolder struct {
	dir  *os.File
	real string
}

func (s *saveFolder) Close() error                    { return nil }
func (s *saveFolder) create(string) (*os.File, error) { return nil, errors.New("unsupported") }
func (s *saveFolder) remove(string) error             { return nil }

func realFolder(string) (string, error) {
	return "", errors.New("unsupported")
}

func (c *Client) openSaveFolder(string) (*saveFolder, error) {
	return nil, errors.New("saving attachments is not supported on this system")
}

func (c *Client) openAttachFolder(string) (*saveFolder, error) {
	return nil, errors.New("attaching files is not supported on this system")
}

func (s *saveFolder) statRegularFile(string) (int64, error) {
	return 0, errors.New("unsupported")
}
