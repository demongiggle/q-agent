//go:build !linux

package localtools

import (
	"context"
	"errors"
)

func applyPatch(context.Context, string, []byte) (string, error) {
	return "", errors.New("apply_patch requires Linux file locking")
}

func readDocument(context.Context, string, []byte) (string, error) {
	return "", errors.New("read_document requires Linux")
}
