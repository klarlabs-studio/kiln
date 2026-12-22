//go:build !unix

package retryreq

import "errors"

var errUnsupported = errors.New("retry requests need a unix system")

func trustedDir(string, int) error { return errUnsupported }

func openTrusted(string, int) ([]byte, int, error) { return nil, 0, errUnsupported }
