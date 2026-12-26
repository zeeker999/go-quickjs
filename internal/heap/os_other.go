//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !windows

package heap

import "errors"

const osReserveAlign = 64 << 10

func osReserve(size uint64) ([]byte, error)  { return nil, errors.ErrUnsupported }
func osMapChunk(size uint64) ([]byte, error) { return nil, errors.ErrUnsupported }
func osCommit(mem []byte) error              { return errors.ErrUnsupported }
func osDecommit(mem []byte) error            { return errors.ErrUnsupported }
func osProtectReadOnly(mem []byte) error     { return errors.ErrUnsupported }
func osRelease(mem []byte) error             { return nil }
