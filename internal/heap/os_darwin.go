//go:build darwin

package heap

import "golang.org/x/sys/unix"

const osReserveAlign = 64 << 10

func osReserve(size uint64) ([]byte, error) {
	return unix.Mmap(-1, 0, int(size), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON|mapNoReserve)
}

func osMapChunk(size uint64) ([]byte, error) {
	return unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
}

func osCommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	if err := unix.Mprotect(mem, unix.PROT_READ|unix.PROT_WRITE); err != nil {
		return err
	}
	// MADV_FREE_REUSE reclaims pages previously marked MADV_FREE_REUSABLE;
	// fresh pages ignore it harmlessly.
	_ = unix.Madvise(mem, unix.MADV_FREE_REUSE)
	return nil
}

func osDecommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	// Mark reusable while writable so Darwin releases physical pages promptly,
	// then remove access so stray reads fault.
	_ = unix.Madvise(mem, unix.MADV_FREE_REUSABLE)
	return unix.Mprotect(mem, unix.PROT_NONE)
}

func osProtectReadOnly(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Mprotect(mem, unix.PROT_READ)
}

func osRelease(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Munmap(mem)
}
