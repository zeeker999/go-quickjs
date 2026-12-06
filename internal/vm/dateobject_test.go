package vm

import (
	"fmt"
	"math"
	"testing"

	intl "github.com/go-quickjs/go-intl"

	"github.com/go-quickjs/go-intl/date"
)

// TestDateObjects pins Date objects made with their date in the same
// allocation: each form of the constructor, a copy that is
// then changed apart from its original, a subclass, a prototype from
// Reflect.construct, coercion, an invalid date, and the function called
// rather than constructed. The answers are Node's, in any time zone.
func TestDateObjects(t *testing.T) {
	t.Parallel()
	const src = `function f() {
  var out = [];
  var a = new Date(0), b = new Date(a), c = new Date("1970-01-02T00:00:00Z"), d = new Date(Date.UTC(2020, 1, 29, 12)), e = new Date(NaN);
  out.push(a.getTime(), b.getTime(), c.getTime(), d.toISOString(), String(e.getTime()), e.toString());
  b.setUTCFullYear(2001); out.push(a.getTime(), b.toISOString(), Object.prototype.toString.call(b), b instanceof Date);
  var g = new Date(2020, 0, 1, 10, 20, 30, 400); out.push(g.getFullYear(), g.getMonth(), g.getHours(), g.getMilliseconds());
  class D extends Date { tag() { return "D" + this.getUTCDate(); } }
  var h = new D(86400000 * 3); out.push(h.tag(), h instanceof D, Object.getPrototypeOf(h) === D.prototype);
  var p = new Date({ valueOf: function () { return 5; } }); out.push(p.getTime(), new Date(8.64e15 + 1).getTime(), new Date(true).getTime());
  var q = Reflect.construct(Date, [7], Object); out.push(Object.getPrototypeOf(q) === Object.prototype, Date.prototype.getTime.call(q));
  out.push(typeof Date(), Object.keys(a).length, JSON.stringify({ a: a }));
  return out.join("|");
}
f()`
	const want = `0|0|86400000|2020-02-29T12:00:00.000Z|NaN|Invalid Date|0|2001-01-01T00:00:00.000Z|[object Date]|true|2020|0|10|400|D4|true|true|5|NaN|1|true|7|string|0|{"a":"1970-01-01T00:00:00.000Z"}`
	fn := compileForTest(t, src)
	r := newTestRuntime(t, Config{})
	v, err := r.Run(fn)
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	got, err := r.ToString(v)
	if err != nil || got.Go() != want {
		t.Errorf("got %v, %v; want %s", got, err, want)
	}
	r.Close()
}

func TestDateTextMatchesParser(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	check := func(text string) {
		t.Helper()
		s := NewString(text)
		got, want := parseDateText[struct{}](r, s), r.dateEnv().Parse(s.codeUnits())
		if math.Float64bits(got) != math.Float64bits(want) && !(math.IsNaN(got) && math.IsNaN(want)) {
			t.Fatalf("%q: got %v, want %v", text, got, want)
		}
	}
	for _, text := range []string{
		"0000-01-01", "0099-12-31T23:59:59Z", "9999-12-31T23:59:59.999Z",
		"1900-02-29", "2000-02-29", "1970-01-01T00:00:00.000Z", "2026-04-31T24:00:00Z",
		"2026-12-05T13:37:00+02:30", "+010000-01-01T00:00:00Z", "2026-12-05T13:37:00",
	} {
		check(text)
	}
	for _, month := range []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"} {
		for _, year := range []int{0, 49, 50, 99, 100, 101, 999, 1900, 2000, 9999} {
			check(fmt.Sprintf("Mon, 31 %s %04d 23:59:59 GMT", month, year))
			for _, zone := range []string{"+0545", "-0030 (Local)", "+0000 (a) 123 (b)", "-2359", "+2400", "+0000 (現地)"} {
				check(fmt.Sprintf("Sun %s 01 %04d 00:00:00 GMT%s", month, year, zone))
			}
		}
	}
	for _, text := range []string{"2024-02-29", "1969-12-31T23:59:59Z", "2000-02-29T12:34:56.789Z",
		"Thu, 01 Jan 1970 00:00:00 GMT", "Mon Feb 29 2000 23:59:59 GMT-0030 (Local Time)",
		"Sun Dec 31 0099 01:02:03 GMT+0530"} {
		for i := range text {
			for b := byte(0); b < 128; b++ {
				check(text[:i] + string(b) + text[i+1:])
			}
		}
	}
}

func TestUTCDateString(t *testing.T) {
	check := func(ms float64) {
		t.Helper()
		got, want := utcDateString[struct{}](ms), date.UTCString(ms)
		if got.Go() != want || !got.ascii || got.Len() != len(want) {
			t.Fatalf("UTC %v: got %q, want %q", ms, got.Go(), want)
		}
	}
	for _, ms := range []float64{math.NaN(), -8.64e15, 8.64e15, -1, 0, 1} {
		check(ms)
	}
	for _, year := range []float64{0, 1, 99, 100, 400, 1900, 2000, 9999, 10000} {
		for month := range 12 {
			ms := date.MakeDate(date.MakeDay(year, float64(month), 1), 0)
			check(ms - 1)
			check(ms)
			check(ms + 45296789)
		}
	}
}

// Check every month the four-digit parser admits, including excess
// days that MakeDay rolls forward and February in year zero.
func TestDateParsedMidnight(t *testing.T) {
	for year := 0; year < 10000; year++ {
		for month := 1; month <= 12; month++ {
			for _, day := range [...]int{1, 31} {
				want := date.MakeDate(date.MakeDay(float64(year), float64(month-1), float64(day)), 0)
				if got := parsedMidnight(year, month, day); got != want {
					t.Fatalf("%04d-%02d-%02d: got %g, want %g", year, month, day, got, want)
				}
			}
		}
	}
}

func TestDateLocalCache(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()

	var envs []*date.Environment
	for _, zone := range []string{"America/New_York", "Asia/Kathmandu"} {
		z, err := intl.LoadTimeZone(r.intlSource(), zone)
		if err != nil {
			t.Fatal(err)
		}
		env, err := date.New(date.Options{TimeZone: z})
		if err != nil {
			t.Fatal(err)
		}
		envs = append(envs, env)
	}
	var d dateState
	var ref date.Date
	for _, stamp := range []float64{-8.64e15, -2208988800123, -1, 0, 1710053999999, 1710054000000, 8.64e15, math.NaN(), 42} {
		d.set(envs[0], stamp)
		envs[0].SetTime(&ref, stamp)
		for _, env := range []*date.Environment{envs[0], envs[1], envs[1], envs[0]} {
			got, ok := d.fields(env)
			want, valid := env.Local(&ref)
			if ok != valid || got != want {
				t.Fatalf("local fields of %g: got %+v (%t), want %+v (%t)", stamp, got, ok, want, valid)
			}
		}
	}
}
