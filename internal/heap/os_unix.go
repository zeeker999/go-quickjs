//go:build linux || freebsd || netbsd || openbsd

package heap

import "golang.org/x/sys/unix"

const osReserveAlign = 64 << 10 // 64 KB satisfies 32 KB block alignment everywhere

// osReserve reserves size bytes of virtual address space with PROT_NONE and
// no swap reservation where supported.
func osReserve(size uint64) ([]byte, error) {
	return unix.Mmap(-1, 0, int(size), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON|mapNoReserve)
}

// osMapChunk maps size bytes of readable and writable anonymous OS memory.
func osMapChunk(size uint64) ([]byte, error) {
	return unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
}

// osCommit makes a previously reserved or decommitted region readable and writable.
func osCommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Mprotect(mem, unix.PROT_READ|unix.PROT_WRITE)
}

// osDecommit makes mem inaccessible and returns its backing pages to the OS.
func osDecommit(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	if err := unix.Mprotect(mem, unix.PROT_NONE); err != nil {
		return err
	}
	_ = unix.Madvise(mem, unix.MADV_DONTNEED)
	return nil
}

// osProtectReadOnly makes mem read-only (immortal pages).
func osProtectReadOnly(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Mprotect(mem, unix.PROT_READ)
}

// osRelease unmaps an entire OS mapping returned by osReserve or osMapChunk.
func osRelease(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	return unix.Munmap(mem)
}
