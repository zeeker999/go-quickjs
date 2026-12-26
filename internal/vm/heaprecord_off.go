//go:build !quickjs_heaprecord

package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// heapRecordEnabled is false in all normal builds so the compiler eliminates
// the recorder branch in runReg before code generation (zero bytes added).
const heapRecordEnabled = false

func (r *Runtime) heapRecStep(st *regState, regs *[1 << 16]Value, w bytecode.RInstr, prevPC, nextPC int) {
}
