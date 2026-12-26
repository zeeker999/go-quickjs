// Package replay implements the binary memory-trace format and deterministic
// 10A replay harness used to evaluate the First Gate in docs/engine-heap-design.md.
package replay

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	traceMagic   = "QJSHEAP1"
	traceVersion = uint32(1)
)

// OpKind identifies a recorded heap operation.
type OpKind uint8

const (
	OpAllocObject     OpKind = iota + 1 // ID=A, InlineCap=Aux8
	OpAllocArray                        // ID=A, InlineCap=Aux8
	OpAllocValueArray                   // ID=A, Cap=B, Kind=heap.Kind(Aux8)
	OpAllocRawArray                     // ID=A, ByteCap=B
	OpAllocString                       // ID=A, ByteLen=B
	OpAllocConsString                   // ID=A, LeftID=B, RightID=C, ByteLen=D
	OpAllocExtern                       // ID=A, InlineCap=Aux8, ExtBytes=Extra64, ExternKind=heap.ExternKind(B)
	OpAllocCell                         // ID=A, ValID=B
	OpAllocFunction                     // ID=A, InlineCap=Aux8, Captures=uint16(B)
	OpStoreInline                       // OwnerID=A, SlotIdx=uint8(B), TargetID=C
	OpSetPropStore                      // OwnerID=A, StoreID=B
	OpStoreProp                         // OwnerID=A, StoreID=B, SlotIdx=C, TargetID=D
	OpSetElems                          // OwnerID=A, StoreID=B, Length=C
	OpStoreElem                         // StoreID=A, SlotIdx=B, TargetID=C
	OpTruncate                          // StoreID=A, NewLen=B
	OpStoreCell                         // CellID=A, TargetID=B
	OpStoreCapture                      // FuncID=A, CapIdx=uint16(B), TargetID=C
	OpSetRoots                          // RootPool[A : A+B]
	OpSafepoint                         // Safepoint poll
	OpLiveCheck                         // WantLiveCount=Extra64, WantMainLiveBytes=uint64(A)|(uint64(B)<<32), MainHeapInuse=uint64(C)|(uint64(D)<<32)
	OpFlattenCons                       // ConsID=A flattened in place (clears Left/Right)
	OpStartTiming                       // End of benchmark Setup; starts timed steady-state Run phase
)

// Event is one compact recorded memory operation (32 bytes, zero Go pointers).
type Event struct {
	Op      OpKind
	Aux8    uint8
	_pad    uint16
	A       uint32
	B       uint32
	C       uint32
	D       uint32
	Extra64 uint64
}

// Trace is a self-contained deterministic memory trace recorded from a benchmark.
type Trace struct {
	Name     string
	MaxID    uint32
	Events   []Event
	RootPool []uint32
}

// AddEvent appends ev to tr and updates MaxID for allocation ops.
func (tr *Trace) AddEvent(ev Event) {
	switch ev.Op {
	case OpAllocObject, OpAllocArray, OpAllocValueArray, OpAllocRawArray,
		OpAllocString, OpAllocConsString, OpAllocExtern, OpAllocCell, OpAllocFunction:
		if ev.A > tr.MaxID {
			tr.MaxID = ev.A
		}
	}
	tr.Events = append(tr.Events, ev)
}

// AddSetRoots appends a root-set snapshot into RootPool and emits OpSetRoots.
func (tr *Trace) AddSetRoots(roots []uint32) {
	off := uint32(len(tr.RootPool))
	tr.RootPool = append(tr.RootPool, roots...)
	tr.Events = append(tr.Events, Event{
		Op: OpSetRoots,
		A:  off,
		B:  uint32(len(roots)),
	})
}

// AddLiveCheck appends an interval live-object cross-check from main's walk.
func (tr *Trace) AddLiveCheck(wantLiveCount, wantMainLiveBytes, mainHeapInuse uint64) {
	tr.Events = append(tr.Events, Event{
		Op:      OpLiveCheck,
		A:       uint32(wantMainLiveBytes),
		B:       uint32(wantMainLiveBytes >> 32),
		C:       uint32(mainHeapInuse),
		D:       uint32(mainHeapInuse >> 32),
		Extra64: wantLiveCount,
	})
}

// LiveCheckFields unpacks the three 64-bit fields of an OpLiveCheck event.
func (ev Event) LiveCheckFields() (wantLiveCount, wantMainLiveBytes, mainHeapInuse uint64) {
	wantLiveCount = ev.Extra64
	wantMainLiveBytes = uint64(ev.A) | (uint64(ev.B) << 32)
	mainHeapInuse = uint64(ev.C) | (uint64(ev.D) << 32)
	return
}

// WriteTrace serializes tr to w in a compact little-endian binary format.
func WriteTrace(w io.Writer, tr *Trace) error {
	bw := bufio.NewWriterSize(w, 256<<10)
	if _, err := bw.WriteString(traceMagic); err != nil {
		return err
	}
	var hdr [28]byte
	binary.LittleEndian.PutUint32(hdr[0:4], traceVersion)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(tr.Name)))
	binary.LittleEndian.PutUint32(hdr[8:12], tr.MaxID)
	binary.LittleEndian.PutUint64(hdr[12:20], uint64(len(tr.Events)))
	binary.LittleEndian.PutUint64(hdr[20:28], uint64(len(tr.RootPool)))
	if _, err := bw.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := bw.WriteString(tr.Name); err != nil {
		return err
	}
	var evBuf [28]byte
	for _, ev := range tr.Events {
		evBuf[0] = byte(ev.Op)
		evBuf[1] = ev.Aux8
		evBuf[2] = 0
		evBuf[3] = 0
		binary.LittleEndian.PutUint32(evBuf[4:8], ev.A)
		binary.LittleEndian.PutUint32(evBuf[8:12], ev.B)
		binary.LittleEndian.PutUint32(evBuf[12:16], ev.C)
		binary.LittleEndian.PutUint32(evBuf[16:20], ev.D)
		binary.LittleEndian.PutUint64(evBuf[20:28], ev.Extra64)
		if _, err := bw.Write(evBuf[:]); err != nil {
			return err
		}
	}
	var rBuf [4]byte
	for _, id := range tr.RootPool {
		binary.LittleEndian.PutUint32(rBuf[:], id)
		if _, err := bw.Write(rBuf[:]); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// ReadTrace decodes a binary trace written by WriteTrace.
func ReadTrace(r io.Reader) (*Trace, error) {
	br := bufio.NewReaderSize(r, 256<<10)
	var magic [8]byte
	if _, err := io.ReadFull(br, magic[:]); err != nil {
		return nil, err
	}
	if string(magic[:]) != traceMagic {
		return nil, fmt.Errorf("replay: invalid trace magic %q", string(magic[:]))
	}
	var hdr [28]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, err
	}
	ver := binary.LittleEndian.Uint32(hdr[0:4])
	if ver != traceVersion {
		return nil, fmt.Errorf("replay: unsupported trace version %d", ver)
	}
	nameLen := binary.LittleEndian.Uint32(hdr[4:8])
	maxID := binary.LittleEndian.Uint32(hdr[8:12])
	numEvents := binary.LittleEndian.Uint64(hdr[12:20])
	numRoots := binary.LittleEndian.Uint64(hdr[20:28])
	if nameLen > 1<<16 {
		return nil, errors.New("replay: trace name too long")
	}
	nameBytes := make([]byte, nameLen)
	if _, err := io.ReadFull(br, nameBytes); err != nil {
		return nil, err
	}
	events := make([]Event, numEvents)
	var evBuf [28]byte
	for i := range events {
		if _, err := io.ReadFull(br, evBuf[:]); err != nil {
			return nil, err
		}
		events[i] = Event{
			Op:      OpKind(evBuf[0]),
			Aux8:    evBuf[1],
			A:       binary.LittleEndian.Uint32(evBuf[4:8]),
			B:       binary.LittleEndian.Uint32(evBuf[8:12]),
			C:       binary.LittleEndian.Uint32(evBuf[12:16]),
			D:       binary.LittleEndian.Uint32(evBuf[16:20]),
			Extra64: binary.LittleEndian.Uint64(evBuf[20:28]),
		}
	}
	rootPool := make([]uint32, numRoots)
	var rBuf [4]byte
	for i := range rootPool {
		if _, err := io.ReadFull(br, rBuf[:]); err != nil {
			return nil, err
		}
		rootPool[i] = binary.LittleEndian.Uint32(rBuf[:])
	}
	return &Trace{
		Name:     string(nameBytes),
		MaxID:    maxID,
		Events:   events,
		RootPool: rootPool,
	}, nil
}
