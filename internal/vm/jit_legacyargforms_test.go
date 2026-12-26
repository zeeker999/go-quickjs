//go:build quickjs_jit

package vm

import "testing"

// TestJITLegacyArgumentsForms holds native code to the answers
// TestLegacyArgumentsForms pins, at every one of the calls: before the code is
// made, in it, and after it is left.
func TestJITLegacyArgumentsForms(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, s := range []struct {
		name string
		c    jitStressConfig
		runs int
	}{
		{"default", jitStressConfig{}, 300},
		{"threshold", jitStressConfig{threshold: true}, 60},
		{"budget", jitStressConfig{threshold: true, budget: 3, deopt: 7}, 120},
	} {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range legacyArgsForms {
				r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: true})
				r.jitStress = s.c
				if got := legacyArgsForTest(t, r, c.src, s.runs); got != c.want {
					t.Errorf("%s: %s\ngot  %s\nwant %s", c.name, c.src, got, c.want)
				}
			}
		})
	}
}
