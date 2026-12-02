# Calls

How a JavaScript call runs in native code, between the register
interpreter's native handlers, the baseline tier's code and the
optimizing tier's: the frame record every call writes in the value
stack, the handlers that make calls, how Go makes the frames it needs
from the records, the calls baseline code makes, the entry word and a
throw's way to its caller. docs/register-interpreter.md describes the
interpreter's call path in Go and the native handlers in general,
internal/jit/README.md the baseline and optimizing tiers' code; this
document is the design of the calls they share.

## Contents

- [The frame record](#the-frame-record)
- [The plain call handlers](#the-plain-call-handlers)
- [Go's frames from the records](#gos-frames-from-the-records)
- [Exits during calls](#exits-during-calls)
- [Calls baseline code makes](#calls-baseline-code-makes)
- [The entry word](#the-entry-word)
- [Code a record returns into](#code-a-record-returns-into)
- [The optimizing tier's driver](#the-optimizing-tiers-driver)
- [Throws](#throws)

## The frame record

Every call a native handler, the Go table or Go itself makes writes a
frame record in the value stack, in the two registers register code
reserves below every call window (`bytecode.RFrameRecRegs`, regcomp's
`gen.window`): four words. The first register's number word is the
continuation the return goes to, a code address, and its pointer word
the caller's closure; the second's are the address of the caller's call
instruction and the caller's window. As V8's frames hold the return
address and the caller's frame pointer in the machine stack, the record
is part of the stack the frames are in, not a structure of the
interpreter's:

- **One chain.** A frame's record lies at its window less 32 bytes, so
  the records are one chain through the value stack down to the base
  frame, whose state its `regState` holds. Nothing pins a record pointer
  and no second stack is checked: the record has no capacity of its
  own, a call limited by the runtime's frame count and the stack's room.
- **One record for every tier.** The continuation says where the return
  goes: the interpreter's continuation (`contB`, `contA`, `contSuper`)
  for an interpreted caller, the code past the call site for a baseline
  caller. A return pops the record -- the caller's window and call --
  and jumps to the continuation, which makes the caller's state again
  from the closure the record holds (its code by the context's `rcOff`,
  a typed entry's typed code), stores the value in the call's register
  and goes on. There is no check of the caller's tier at the return.
- **The stack top given back** is the caller's window past its
  registers, which is at least every live register of a frame below:
  register code takes a call's window above every register live across
  the call, and nothing between the window's set-up and the call writes
  the record's two registers.
- **Addresses in number words.** The continuation and the call's address
  are in number words, which the collector does not read as pointers;
  the closure and the window are pointer words, stored as any Value is.

A window Go makes at the stack's top -- `apply`'s, `super()`'s,
`Reflect.construct`'s, a generator's step -- leaves the record's two
registers below it too, and the Go table's `rhCallW` writes the same
record, with no continuation.

## The plain call handlers

`call_w` and `call_method_w` natively are one handler each in every
variant, entered by the site cache's kind (`regCallCache`): a callee the
cache holds, entered as it is or with the cache's this and of no mark,
is one test of the kind and a jump to the call's fast entry, which knows
the frame keeps no arguments; a leaf -- a body answered from the window
or the closure with no frame -- is tried first. The fast entry checks
the stack's room and the depth, makes the callee's bindings past its
arguments undefined, writes the record and the context's state of the
callee (its closure, code, caches), and dispatches the callee's first
instruction. The rarer entries -- a frame that keeps its arguments, a
construction, `apply`'s target -- are the same handler's, out of line.
A tail call that gives its frame away writes no record: the callee's
frame is the caller's, its record the caller's.

## Go's frames from the records

A call's Go frame (`frame`, kind `regFrameCall`, keeping no arguments)
is not written by a native call. Go makes it from the record when it
needs it (`nativeMake`): at an exit, and in the Go functions the
handlers call with no exit that read the frame (`nativeMakeTop`); those
that read only its closure -- a construction's object, a literal -- read
the context's. A construction's, `super()`'s, a frame that keeps its
arguments and a generator's step are made by the call, above frames Go
may not have made, which it makes past them. Each frame's position is
its record's call. So a native call writes four words and the
interpreter's state of the callee, and a stack trace, `f.caller`, the
debugger and an exit see the frames they would in Go.

## Exits during calls

An exit -- an operation no handler finishes, a miss its Go handler
takes -- leaves the records as they are: the exit stub makes the top
frame's Go state where it is not made (`nativeTop`), Go makes the frames
below it from their records as it needs them, and the code goes on at
the pc the Go handler gives. Where a frame ends in Go -- its return, or
a throw -- Go pops its record and goes on at its continuation as a
native return does, so the continuation does not know whether Go or
native code returned to it. Native code calls native code without
recursing on the Go stack: the native loop (`nativeDrive`) enters the
code once and again after each exit Go finishes, however deep the
records are.

## Calls baseline code makes

`call_w`, `call_method_w`, their tail calls and `new_w` in baseline
code are made by the owned handlers (`native_owned_<arch>.s`, built with
the JIT alone): the interpreter's call handlers but for three things.
The record's continuation is the caller's baseline code past the call,
which the code puts in the context (`nativeCtx.blRet`); the callee is
entered at its entry word (below); and a call answered with no frame --
a leaf, a built-in -- goes on at the code past the call (`blNext`). The
return, `ret`'s handler as every return, jumps to the continuation,
which makes the caller's state the top frame's again, stores the value
and takes the baseline table back. A call between two functions with
baseline code so meets no dispatch table and no pc map either way, as a
call between two of V8's Sparkplug frames meets no interpreter. Where
the code records feedback it counts the call at its site itself, at an
address fixed at the compile; the plain handlers are byte for byte what
they were.

## The entry word

A template's entry word (`closureCode.jitBLEntry`) is the address its
calls enter: its baseline code's start where it has some, 0 where not,
and then the call goes through the dispatch table as an interpreted
call does. The owned handlers jump to it; Go enters a frame it starts at
its first instruction -- a callback a built-in calls, a frame Go makes
-- at the entry word too (`nativeEntryOf`, the context's `enterAt`),
the pinned registers loaded as the handlers' entry loads them. The
events that change a function's code change the word: the baseline
compile's install sets it, the flush and a template's code let go of
clear it. Nothing is asked at the call, as V8's Call builtin jumps to
the code its function's entry names.

## Code a record returns into

A record's continuation may be an address in a template's baseline code
while a callee runs. The JIT's flush, the cache's victims when it makes
room and the memory limit's settle keep code a live record returns into
(`blOnStack`): Go scans the value stack's number words up to its high
water for addresses in the code's range, and keeps what one falls in.

## The optimizing tier's driver

Go drives a frame in optimized code a stretch at a time: one stretch of
native code and how it left (`jitDriveStep`, over the run's state in a
`jitDrive`: the frame, its code, its window, where it goes on, how its
stretches are judged, the code held), then the next, until the frame
ends. A run's state lives in that value, not in a loop's Go locals, so
that the native loop can drive a level the interpreter's handlers
entered as Go drives one it entered itself.

## Throws

Every continuation a record names has a second address 16 bytes before
it (`throwPrefix`: the interpreter's `contB`, `contA` and `contSuper`,
and each owned call's continuation in baseline code): a jump to the
continuation's handler search, through the exit stub. A callee that ends
with a throw ends in Go (`nativeEnd`), which pops its frame as for a
return and makes the caller the top frame. Where the caller's handler
table -- its register code's, the same in every tier -- has a handler at
the call (`regCatches`), Go leaves the error pending on the caller's
state at the call (`regState.pend`), sets the context's miss and enters
the code at the record's continuation less 16 (`nativeThrow`); the exit
stub there runs the call's miss function (`nativeCallMiss`), which
throws what is pending, and the code goes on at the handler, in the
caller's tier. Where it has none, Go ends the caller with the throw
itself and goes on to its record in turn, as V8's unwinder drops a frame
whose handler table has no entry for its pc: a throw caught n frames up
enters the code once. The normal return tests no flag: an exceptional
completion is the other return address. A continuation of another tier
has its own search at its second address, which Go reaches the same
way, not knowing the caller's tier.
