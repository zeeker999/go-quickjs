package main

import (
	"fmt"
	"slices"
	"strings"
)

// The budget of a run with -budget, which keeps a package's tests from
// growing unseen. A run that passed fails yet where a test of the times' file
// took more than budgetGrown times the CPU seconds the file gives it and
// budgetSlack more, where any other took more than budgetUnnamed seconds, and
// where all of them together took more CPU than the flag's seconds: tests by
// the hundred, each short, are what makes a lane long. Each limit is of the
// machine the file's seconds are of: on one slower it is as much longer as
// the tests the file names are there (speed).
const (
	budgetGrown   = 3
	budgetSlack   = 15
	budgetUnnamed = 30
)

// speed is how many times the seconds of times the machine takes: the
// median of the tests that have a time of 5 seconds or more and ran, by
// spent, what each took. It is 1 of a faster machine, and of a run of too few
// of them to say.
func speed(times []timed, spent map[string]float64) float64 {
	var ratios []float64
	for _, t := range times {
		if s, ok := spent[t.name]; ok && t.seconds >= 5 {
			ratios = append(ratios, s/t.seconds)
		}
	}
	if len(ratios) < 10 {
		return 1
	}
	slices.Sort(ratios)
	return max(1, ratios[len(ratios)/2])
}

// overBudget is an error naming what is over the budget, with what it took,
// and nil where nothing is. spent is the CPU seconds of the tests that had a
// process of their own, results has every test's seconds, and total is the CPU
// seconds of all, which may be limit; path is the times' file.
func overBudget(times []timed, spent map[string]float64, results []result, total, limit float64, path string) error {
	by := speed(times, spent)
	of := map[string]float64{}
	for _, t := range times {
		of[t.name] = t.seconds
	}
	var over []string
	for _, r := range results {
		took, ok := spent[r.test]
		if !ok {
			took = r.elapsed
		}
		took /= by
		switch seconds, named := of[r.test]; {
		case named && took > float64(budgetGrown*seconds)+budgetSlack:
			over = append(over, fmt.Sprintf("%s took %.0f s, and %s has it at %g", r.test, took, path, seconds))
		case !named && took > budgetUnnamed:
			over = append(over, fmt.Sprintf("%s took %.0f s, and is not in %s", r.test, took, path))
		}
	}
	if total /= by; total > limit {
		over = append(over, fmt.Sprintf("the %d tests took %.0f s of CPU, and -budget gives them %.0f", len(results), total, limit))
	}
	if len(over) == 0 {
		return nil
	}
	slow := ""
	if by > 1 {
		slow = fmt.Sprintf(" (in the seconds of the times' file, of which this machine takes %.1f for one)", by)
	}
	return fmt.Errorf("the tests pass and are over their time%s:\n\t%s\nHave them find what they find in less or, where they cannot, raise the number and say why in the commit",
		slow, strings.Join(over, "\n\t"))
}
