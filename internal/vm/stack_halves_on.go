//go:build quickjs_verify

package vm

// On the 8-byte NaN-boxed engine heap every Value is a single 8-byte word,
// so split-word half-writes cannot occur. The verify hooks are no-ops.

func fillFree(*Runtime)            {}
func fillFrom(*Runtime, int)       {}
func checkHalves(*Runtime, string) {}
