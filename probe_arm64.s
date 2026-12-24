#include "textflag.h"

// Each loops R0 times over a call of leaf, as entering native code does,
// with what stands before the jump: nothing, an ISB, or a compare of a
// per-thread mark with a global count.

TEXT leaf<>(SB), NOSPLIT|NOFRAME, $0-0
	ADD $1, R3, R3
	RET

TEXT enterPlain<>(SB), NOSPLIT|NOFRAME, $0-0
	JMP (R4)

TEXT enterISB<>(SB), NOSPLIT|NOFRAME, $0-0
	ISB $15
	JMP (R4)

TEXT enterMark<>(SB), NOSPLIT|NOFRAME, $0-0
	WORD $0xd53bd049 // mrs x9, tpidr_el0
	MOVD (R5), R9
	MOVD (R6), R10
	CMP R9, R10
	BNE stale
	JMP (R4)
stale:
	ISB $15
	MOVD R10, (R5)
	JMP (R4)

#define LOOP(name, enter) \
TEXT name(SB), NOSPLIT, $16-24; \
	MOVD n+0(FP), R7; \
	MOVD mark+8(FP), R5; \
	MOVD count+16(FP), R6; \
	MOVD $leaf<>(SB), R4; \
again: \
	BL enter(SB); \
	SUBS $1, R7, R7; \
	BNE again; \
	RET

LOOP(·loopPlain, enterPlain<>)
LOOP(·loopISB, enterISB<>)
LOOP(·loopMark, enterMark<>)

// ctr is CTR_EL0.
TEXT ·ctr(SB), NOSPLIT, $0-8
	MRS CTR_EL0, R0
	MOVD R0, ret+0(FP)
	RET

// flush cleans and invalidates the lines of [p, p+n), 64 bytes a step.
TEXT ·flush(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVD n+8(FP), R1
	ADD R0, R1, R1
	MOVD R0, R6
data:
	WORD $0xd50b7b26 // dc cvau, x6
	ADD $64, R6, R6
	CMP R1, R6
	BLO data
	DSB $11
	MOVD R0, R6
instr:
	WORD $0xd50b7526 // ic ivau, x6
	ADD $64, R6, R6
	CMP R1, R6
	BLO instr
	DSB $11
	ISB $15
	RET
