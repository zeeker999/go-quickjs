package vm

import (
	"math"
	"strings"
	"time"
	"unsafe"

	intl "github.com/go-quickjs/go-intl"
	"github.com/go-quickjs/go-intl/date"
	"github.com/go-quickjs/go-intl/temporal"
)

// Date, on go-intl's date package, which is V8's Date apart from any
// engine: its time values, local time through V8's offset cache, the
// strings it writes, and Date.parse.
//
// A Date remembers the local time read when its value was set.
// The offset cache's answers depend on the order of its queries.
// Only the breakdown into calendar fields can wait until a getter.
//
// The engine has no ambient access to the clock or the local zone unless the
// host provides them, so both come from the runtime rather than from the
// process. That keeps a sandboxed script from reading the wall clock when the
// host does not want it to.

// dateOf recovers a Date object's date from a receiver.
func (r *Runtime) dateOf(this Value, name string) (*dateState, error) {
	if !this.IsObject() || this.Object().class != ClassDate {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	d := inlineDate(this.Object())
	if d == nil {
		return nil, r.throwTypeError("%s called on an uninitialized Date", name)
	}
	return d, nil
}

// dateValueOf recovers a Date's time value from a receiver.
func (r *Runtime) dateValueOf(this Value, name string) (float64, error) {
	d, err := r.dateOf(this, name)
	if err != nil {
		return 0, err
	}
	return d.Value(), nil
}

// dateEnv is local time as this runtime's Dates reckon it: its zone, its
// clock, and the locale the zone's names are written in.
func (r *Runtime) dateEnv() *date.Environment {
	if r.dates != nil {
		return r.dates
	}
	opts := date.Options{Source: r.intlSource(), TimeZone: r.timeZone, Now: r.clock, Compat: r.intlCompat()}
	if loc, err := intl.ParseLocale(r.Locale()); err == nil {
		opts.Locale = &loc
	}
	env, err := date.New(opts)
	if err != nil {
		// The data is embedded; what it cannot name is written as an
		// offset, from the root locale's.
		opts.Locale = &intl.Locale{}
		env, _ = date.New(opts)
	}
	r.dates = env
	return env
}

// dateObject is a Date object and its date, which every Date has, in one
// allocation.
type dateObject struct {
	Object
	side extElems
	d    dateState
}

// newDateObject is a Date object of prototype proto, and its date, to be set.
func newDateObject(proto *Object) (*Object, *dateState) {
	x := &dateObject{Object: Object{shape: rootFor(ClassDate, proto), class: ClassDate, flags: objExtensible | objHasExt}}
	return &x.Object, &x.d
}

// inlineDate returns the embedded state of an initialized Date. A generic
// object of this class has the ordinary data extension instead.
func inlineDate(o *Object) *dateState {
	if o.flags&(objHasExt|objHasData) != objHasExt {
		return nil
	}
	return &(*dateObject)(unsafe.Pointer(o)).d
}

// newDateObjectAt is a Date object of prototype proto with a time value,
// clipped.
func (r *Runtime) newDateObjectAt(proto *Object, t float64) *Object {
	o, d := newDateObject(proto)
	d.set(r.dateEnv(), t)
	return o
}

// parseDateText reads flat ISO and GMT dates without widening it.
// The instantiation keeps the scanner outside the hot VM code.
func parseDateText[T any](r *Runtime, s *String) float64 {
	t := s.s
	if !s.ascii || len(t) != s.length || (len(t) != 10 && len(t) != 20 && len(t) != 24) ||
		t[4] != '-' || t[7] != '-' || len(t) > 10 && (t[10] != 'T' || t[13] != ':' ||
		t[16] != ':' || t[len(t)-1] != 'Z') {
		return parseOtherDate[T](r, s)
	}
	century, year, month, day := datePair(t, 0), datePair(t, 2), datePair(t, 5), datePair(t, 8)
	if century < 0 || year < 0 || month < 1 || month > 12 || day < 1 || day > 31 {
		return r.parseDate(s)
	}
	// Four-digit years are inside TimeClip's range. The day count
	// normalizes a day past the end of a short month.
	d := parsedMidnight(century*100+year, month, day)
	if len(t) == 10 {
		return d
	}
	hour, minute, second := datePair(t, 11), datePair(t, 14), datePair(t, 17)
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 || second < 0 || second > 59 {
		return r.parseDate(s)
	}
	ms := 0
	if len(t) == 24 {
		frac, last := datePair(t, 20), t[22]-'0'
		if t[19] != '.' || frac < 0 || last > 9 {
			return r.parseDate(s)
		}
		ms = frac*10 + int(last)
	}
	return d + float64(((hour*60+minute)*60+second)*1000+ms)
}

// parsedMidnight counts days from March 1 of year -400, putting
// leap days at the end of the year and keeping divisions unsigned.
// The Unix epoch is day 865565. Four-digit years fit exactly in
// milliseconds, even when an excess day rolls into the next month.
func parsedMidnight(year, month, day int) float64 {
	y, m := uint32(year+400), uint32(month)
	if m <= 2 {
		y--
		m += 12
	}
	days := 365*y + y/4 - y/100 + y/400 + (153*(m-3)+2)/5
	return float64(float64(int(days)+day-1-865565) * 86400000)
}

func parseOtherDate[T any](r *Runtime, s *String) float64 {
	t := s.s
	if s.ascii && len(t) == s.length && len(t) >= 29 && len(t) <= 128 {
		if v, ok := parseGMTDate[T](t); ok {
			return v
		}
	}
	return r.parseDate(s)
}

func datePair(t string, i int) int {
	x, y := t[i]-'0', t[i+1]-'0'
	if x > 9 || y > 9 {
		return -1
	}
	return int(x)*10 + int(y)
}

// parseGMTDate reads the two English date forms with an explicit GMT
// offset. Other spellings and years the legacy parser may reinterpret
// are left to it.
func parseGMTDate[T any](t string) (float64, bool) {
	var yearAt, dayAt, monthAt, offset int
	switch {
	case len(t) == 29 && t[3:5] == ", " && t[7] == ' ' && t[11] == ' ' && t[25:] == " GMT":
		yearAt, dayAt, monthAt = 12, 5, 8
	case len(t) >= 33 && t[3] == ' ' && t[7] == ' ' && t[10] == ' ' && t[24:28] == " GMT" && (t[28] == '+' || t[28] == '-'):
		yearAt, dayAt, monthAt = 11, 8, 4
		h, m := datePair(t, 29), datePair(t, 31)
		if h < 0 || h > 23 || m < 0 || m > 59 {
			return 0, false
		}
		offset = h*60 + m
		if t[28] == '-' {
			offset = -offset
		}
		// Only one complete parenthesized zone name can be ignored.
		if len(t) > 33 && (len(t) < 36 || t[33:35] != " (" || t[len(t)-1] != ')' ||
			strings.IndexByte(t[35:len(t)-1], ')') >= 0 || strings.IndexByte(t[35:len(t)-1], '(') >= 0) {
			return 0, false
		}
	default:
		return 0, false
	}
	switch t[:3] {
	case "Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat":
	default:
		return 0, false
	}
	var month int
	switch t[monthAt : monthAt+3] {
	case "Jan":
		month = 1
	case "Feb":
		month = 2
	case "Mar":
		month = 3
	case "Apr":
		month = 4
	case "May":
		month = 5
	case "Jun":
		month = 6
	case "Jul":
		month = 7
	case "Aug":
		month = 8
	case "Sep":
		month = 9
	case "Oct":
		month = 10
	case "Nov":
		month = 11
	case "Dec":
		month = 12
	default:
		return 0, false
	}
	century, year, day := datePair(t, yearAt), datePair(t, yearAt+2), datePair(t, dayAt)
	i := yearAt + 5
	if century < 1 || year < 0 || day < 1 || day > 31 ||
		t[i-1] != ' ' || t[i+2] != ':' || t[i+5] != ':' {
		return 0, false
	}
	h, m, sec := datePair(t, i), datePair(t, i+3), datePair(t, i+6)
	if h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 59 {
		return 0, false
	}
	d := parsedMidnight(century*100+year, month, day)
	return d + float64(((h*60+m-offset)*60+sec)*1000), true
}

// parseDate widens short ASCII input into stack storage for the parser.
// Other strings supply their UTF-16 code units directly.
func (r *Runtime) parseDate(s *String) float64 {
	var buf [128]uint16
	if !s.ascii || s.length > len(buf) || s.units16() != nil {
		return r.dateEnv().Parse(s.codeUnits())
	}
	text := s.Go()
	u := buf[:len(text)]
	for i := range u {
		u[i] = uint16(text[i])
	}
	return r.dateEnv().Parse(u)
}

// now returns the current time value, from the host's clock if one was
// supplied.
func (r *Runtime) now() float64 {
	if r.clock != nil {
		return float64(r.clock().UnixMilli())
	}
	return float64(time.Now().UnixMilli())
}

func (r *Runtime) initDateBuiltins() {
	r.proto.date = newObject(r.proto.object, ClassObject)
	p := r.proto.date

	ctor := r.newCtor("Date", 7, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if rt.newTarget().IsUndefined() {
			// Called rather than constructed, Date ignores its arguments and
			// reports the current time as a string. It is the only constructor
			// that does something else entirely without `new`.
			return Str(NewString(rt.dateEnv().String(rt.now()))), nil
		}
		switch len(args) {
		case 0:
			return Obj(rt.newDateObjectAt(rt.proto.date, rt.now())), nil
		case 1:
			v := args[0]
			if v.IsNumber() {
				return Obj(rt.newDateObjectAt(rt.proto.date, v.Number())), nil
			}
			// Copy a Date's time value without invoking its conversion methods.
			if o := v.Object(); o != nil && o.class == ClassDate {
				t := math.NaN()
				if d := inlineDate(o); d != nil {
					t = d.Value()
				}
				return Obj(rt.newDateObjectAt(rt.proto.date, t)), nil
			}
			// Otherwise it is a time value, a date string, or an object whose
			// primitive form is one of those.
			prim, err := rt.toPrimitive(args[0], hintDefault)
			if err != nil {
				return Undefined, err
			}
			if prim.IsString() {
				return Obj(rt.newDateObjectAt(rt.proto.date, parseDateText[struct{}](rt, prim.String()))), nil
			}
			n, err := rt.toNumber(prim)
			if err != nil {
				return Undefined, err
			}
			return Obj(rt.newDateObjectAt(rt.proto.date, n)), nil
		default:
			local, err := rt.dateFromParts(args)
			if err != nil {
				return Undefined, err
			}
			o, d := newDateObject(rt.proto.date)
			d.setLocal(rt.dateEnv(), local)
			return Obj(o), nil
		}
	})

	r.defMethod(ctor, "now", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Float(rt.now()), nil
	})
	// Applied without a frame, by the interpreter and by native code.
	setElemOp(r, ctor.getOwn(r.atoms.intern("now")).value().Object(), elemDateNow)
	r.defMethod(ctor, "parse", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.toString(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		return Float(parseDateText[struct{}](rt, s)), nil
	})
	r.defMethod(ctor, "UTC", 7, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if len(args) == 0 {
			return Float(math.NaN()), nil
		}
		t, err := rt.dateFromParts(args)
		if err != nil {
			return Undefined, err
		}
		return Float(date.TimeClip(t)), nil
	})

	r.defMethod(p, "getTime", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.dateValueOf(this, "Date.prototype.getTime")
		if err != nil {
			return Undefined, err
		}
		return Float(t), nil
	})
	r.defMethod(p, "valueOf", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.dateValueOf(this, "Date.prototype.valueOf")
		if err != nil {
			return Undefined, err
		}
		return Float(t), nil
	})
	r.defMethod(p, "toTemporalInstant", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.dateValueOf(this, "Date.prototype.toTemporalInstant")
		if err != nil {
			return Undefined, err
		}
		if math.IsNaN(t) {
			return Undefined, rt.throwRangeError("invalid time value")
		}
		instant, err := temporal.InstantFromEpochMilliseconds(int64(t))
		if err != nil {
			return Undefined, rt.temporalErr(err)
		}
		rt.buildTemporal()
		return temporalObject(rt.temporalInstantProto, instant), nil
	})
	r.defMethod(p, "setTime", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := rt.dateOf(this, "Date.prototype.setTime")
		if err != nil {
			return Undefined, err
		}
		n, err := rt.toNumber(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		return Float(d.set(rt.dateEnv(), n)), nil
	})

	// The field accessors differ only in which component they read, so they
	// are defined from a table. The local ones read the fields V8 keeps, the
	// UTC ones the time value taken apart.
	type field struct {
		name string
		get  func(date.Fields) int64
	}
	fields := []field{
		{"FullYear", func(f date.Fields) int64 { return f.Year }},
		// Months are zero-based, which is the language's most notorious wart.
		{"Month", func(f date.Fields) int64 { return int64(f.Month) }},
		{"Date", func(f date.Fields) int64 { return int64(f.Day) }},
		{"Day", func(f date.Fields) int64 { return int64(f.Weekday) }},
		{"Hours", func(f date.Fields) int64 { return int64(f.Hour) }},
		{"Minutes", func(f date.Fields) int64 { return int64(f.Minute) }},
		{"Seconds", func(f date.Fields) int64 { return int64(f.Second) }},
		{"Milliseconds", func(f date.Fields) int64 { return int64(f.Millisecond) }},
	}
	for _, f := range fields {
		for _, utc := range []bool{false, true} {
			name := "get" + f.name
			if utc {
				name = "getUTC" + f.name
			}
			get, isUTC := f.get, utc
			method := "Date.prototype." + name
			r.defMethod(p, name, 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
				d, err := rt.dateOf(this, method)
				if err != nil {
					return Undefined, err
				}
				if isUTC {
					if math.IsNaN(d.Value()) {
						return Float(math.NaN()), nil
					}
					return Float(float64(get(date.BreakDown(d.Value())))), nil
				}
				local, ok := d.fields(rt.dateEnv())
				if !ok {
					return Float(math.NaN()), nil
				}
				return Float(float64(get(local))), nil
			})
		}
	}

	r.defMethod(p, "getTimezoneOffset", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.dateValueOf(this, "Date.prototype.getTimezoneOffset")
		if err != nil {
			return Undefined, err
		}
		return Float(rt.dateEnv().TimezoneOffset(t)), nil
	})

	// The setters share a shape too: each replaces one or more components and
	// leaves the rest alone.
	setters := []struct {
		name  string
		start int // index of the first component in the parts list
		count int
	}{
		{"FullYear", 0, 3},
		{"Month", 1, 2},
		{"Date", 2, 1},
		{"Hours", 3, 4},
		{"Minutes", 4, 3},
		{"Seconds", 5, 2},
		{"Milliseconds", 6, 1},
	}
	for _, s := range setters {
		for _, utc := range []bool{false, true} {
			name := "set" + s.name
			if utc {
				name = "setUTC" + s.name
			}
			start, count, isUTC := s.start, s.count, utc
			method := "Date.prototype." + name
			r.defMethod(p, name, count, func(rt *Runtime, this Value, args []Value) (Value, error) {
				d, err := rt.dateOf(this, method)
				if err != nil {
					return Undefined, err
				}
				v, err := rt.setDateParts(d, args, start, count, isUTC)
				if err != nil {
					return Undefined, err
				}
				return Float(v), nil
			})
		}
	}

	// Formatting.
	format := func(name string, write func(env *date.Environment, t float64) string) {
		method := "Date.prototype." + name
		r.defMethod(p, name, 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
			t, err := rt.dateValueOf(this, method)
			if err != nil {
				return Undefined, err
			}
			return Str(NewString(write(rt.dateEnv(), t))), nil
		})
	}
	format("toString", (*date.Environment).String)
	format("toDateString", (*date.Environment).DateString)
	format("toTimeString", (*date.Environment).TimeString)
	r.defMethod(p, "toUTCString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.dateValueOf(this, "Date.prototype.toUTCString")
		if err != nil {
			return Undefined, err
		}
		return Str(utcDateString[struct{}](t)), nil
	})
	// The three toLocale methods are Intl.DateTimeFormat with the fields each
	// of them stands for, which is what ECMA-402 defines them as.
	locale := func(name string, required, defaults intl.DateTimeComponents) {
		method := "Date.prototype." + name
		r.defMethod(p, name, 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
			t, err := rt.dateValueOf(this, method)
			if err != nil {
				return Undefined, err
			}
			if math.IsNaN(t) {
				return Str(NewString("Invalid Date")), nil
			}
			d, err := rt.newDateTimeFormat(method, args, required, defaults, "")
			if err != nil {
				return Undefined, err
			}
			text, err := rt.formatDateTime(d, Float(t))
			if err != nil {
				return Undefined, err
			}
			return Str(NewString(text)), nil
		})
	}
	locale("toLocaleString", intl.ComponentsAny, intl.ComponentsAll)
	locale("toLocaleDateString", intl.ComponentsDate, intl.ComponentsDate)
	locale("toLocaleTimeString", intl.ComponentsTime, intl.ComponentsTime)

	r.defMethod(p, "toISOString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.dateValueOf(this, "Date.prototype.toISOString")
		if err != nil {
			return Undefined, err
		}
		text, ok := date.ISOString(t)
		if !ok {
			// Unlike the other formatters, this one reports the invalid date
			// rather than returning a placeholder string.
			return Undefined, rt.throwRangeError("Invalid time value")
		}
		return Str(NewString(text)), nil
	})
	r.defMethod(p, "toJSON", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// Unlike the rest of the prototype this one is generic: it asks the
		// receiver for a number and then for a string, and anything that
		// answers both will do. JSON.stringify calls it on whatever it finds.
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		num, err := rt.toPrimitive(Obj(o), hintNumber)
		if err != nil {
			return Undefined, err
		}
		// A date that cannot be represented serializes as null rather than
		// throwing, which is the one place the two formatters disagree.
		if num.IsNumber() && (math.IsNaN(num.Number()) || math.IsInf(num.Number(), 0)) {
			return Null, nil
		}
		fn, err := rt.getProp(o, rt.atoms.intern("toISOString"), Obj(o))
		if err != nil {
			return Undefined, err
		}
		if !isCallable(fn) {
			return Undefined, rt.throwTypeError("toISOString is not a function")
		}
		return rt.call(fn, Obj(o), nil)
	})

	// Date is the only built-in whose default coercion hint is string, which
	// is why `date + ""` concatenates but `date - 0` subtracts.
	r.defSymbolMethod(p, r.wellKnown.toPrimitive, "[Symbol.toPrimitive]", 1,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			if !this.IsObject() {
				return Undefined, rt.throwTypeError("Date[Symbol.toPrimitive] requires an object")
			}
			// The hint is compared as given rather than coerced: a String
			// object holding "number" is not the hint "number".
			h := arg(args, 0)
			if !h.IsString() {
				return Undefined, rt.throwTypeError(
					"invalid hint for Date[Symbol.toPrimitive]")
			}
			var want hint
			switch h.String().Go() {
			case "number":
				want = hintNumber
			case "string", "default":
				// Date is the only built-in whose default is string.
				want = hintString
			default:
				return Undefined, rt.throwTypeError(
					"invalid hint %q for Date[Symbol.toPrimitive]", h.String().Go())
			}
			return rt.ordinaryToPrimitive(this, want)
		})
	// The method is not writable, which is how a script can tell it apart from
	// one a program installed.
	if pd := p.getOwn(r.atoms.internSymbol(r.wellKnown.toPrimitive)); pd.ok() {
		pd.setFlags(pd.flags() &^ propWritable)
	}
}

// dateFromParts is the time value the Date constructor's and Date.UTC's
// year, month, day and time arguments make, before either reads it as
// local time or UTC: every argument converted in order, and a year of two
// digits taken as 19xx.
func (r *Runtime) dateFromParts(args []Value) (float64, error) {
	parts := [7]float64{0, 0, 1, 0, 0, 0, 0}
	for i := 0; i < len(parts) && i < len(args); i++ {
		v := args[i]
		if v.Kind() == KindNumber {
			parts[i] = v.Number()
			continue
		}
		n, err := r.toNumber(v)
		if err != nil {
			return 0, err
		}
		parts[i] = n
	}
	year := parts[0]
	if !math.IsNaN(year) {
		if y := math.Trunc(year); y >= 0 && y <= 99 {
			year = 1900 + y
		}
	}
	return date.MakeDate(date.MakeDay(year, parts[1], parts[2]),
		date.MakeTime(parts[3], parts[4], parts[5], parts[6])), nil
}

// setDateParts replaces count components starting at start, leaving the rest
// of the date as it was, and sets the date's value: the local components,
// read through the offset cache, made a time value again, or the UTC ones.
// It returns the value set, or NaN left unset for an invalid date.
func (r *Runtime) setDateParts(d *dateState, args []Value, start, count int, utc bool) (float64, error) {
	// The time value is read before any argument is converted, and every
	// argument is converted, in order, before anything else happens: a
	// valueOf can see that it was called, and it is called even when the date
	// is already invalid or an earlier argument was NaN.
	t := d.Value()
	n := count
	if n > len(args) {
		n = len(args)
	}
	if n < 1 {
		// The first argument is not optional: setHours() means setHours(NaN).
		n = 1
	}
	var given [7]float64
	for i := 0; i < n; i++ {
		v, err := r.toNumber(arg(args, i))
		if err != nil {
			return 0, err
		}
		given[i] = v
	}
	return r.applyDateParts(d, t, given[:n], start, utc), nil
}

// applyDateParts replaces the components starting at start with given, in a
// date whose time value was t when it was read, and sets the date's value.
func (r *Runtime) applyDateParts(d *dateState, t float64, given []float64, start int, utc bool) float64 {
	env := r.dateEnv()
	// Setting a component of an invalid date leaves it invalid, except for
	// setFullYear, which the specification lets revive one from the epoch:
	// +0 read as it is, not as local time.
	var base float64
	switch {
	case math.IsNaN(t) && start != 0:
		return math.NaN()
	case math.IsNaN(t):
		base = 0
	case utc:
		base = t
	default:
		base = env.LocalTime(t)
	}
	f := date.BreakDown(base)
	parts := [7]float64{float64(f.Year), float64(f.Month), float64(f.Day),
		float64(f.Hour), float64(f.Minute), float64(f.Second), float64(f.Millisecond)}
	copy(parts[start:], given)
	v := date.MakeDate(date.MakeDay(parts[0], parts[1], parts[2]),
		date.MakeTime(parts[3], parts[4], parts[5], parts[6]))
	if utc {
		return d.set(env, v)
	}
	return d.setLocal(env, v)
}

// utcDateString writes the fixed-width English UTC form in one
// allocation. Other year widths use the general date formatter.
// Like parseDateText, it is instantiated outside the hot VM code.
func utcDateString[_ any](t float64) *String {
	// Midnight UTC at the start of years 0 and 10000. NaN
	// also takes the general path.
	if !(t >= -62167219200000 && t < 253402300800000) {
		return NewString(date.UTCString(t))
	}
	f := date.BreakDown(t)
	const days = "SunMonTueWedThuFriSat"
	const months = "JanFebMarAprMayJunJulAugSepOctNovDec"
	x := new(string32)
	out, b := &x.String, x.b[:29]
	copy(b, "Sun, 00 Jan 0000 00:00:00 GMT")
	copy(b[:3], days[3*f.Weekday:3*f.Weekday+3])
	copy(b[8:11], months[3*f.Month:3*f.Month+3])
	pair := func(i, n int) { b[i], b[i+1] = '0'+byte(uint32(n)/10), '0'+byte(uint32(n)%10) }
	pair(5, f.Day)
	year := uint32(f.Year)
	pair(12, int(year/100))
	pair(14, int(year%100))
	pair(17, f.Hour)
	pair(20, f.Minute)
	pair(23, f.Second)
	out.setBytes(b)
	out.length, out.ascii = len(b), true
	return out
}

// dateState keeps UTC milliseconds and a local cache. A different
// environment invalidates the cached local time.
type dateState struct {
	value float64
	local int64
	env   *date.Environment
}

func (d *dateState) set(env *date.Environment, t float64) float64 {
	d.value = date.TimeClip(t)
	d.env = env
	if !math.IsNaN(d.value) {
		d.local = int64(env.LocalTime(d.value))
	} else {
		d.local = 0
	}
	return d.value
}

func (d *dateState) setLocal(env *date.Environment, t float64) float64 {
	return d.set(env, env.UTC(t))
}

func (d *dateState) readFields(env *date.Environment) (date.Fields, bool) {
	if math.IsNaN(d.value) {
		return date.Fields{}, false
	}
	local := d.uncachedLocal(env)
	// As in date.Environment.Local, take the millisecond from
	// the UTC time value, including for dates before the epoch.
	f := date.BreakDown(local)
	ms := int64(d.value) % 1000
	if ms < 0 {
		ms += 1000
	}
	f.Millisecond = int(ms)
	return f, true
}

func (d *dateState) Value() float64 { return d.value }

// uncachedLocal is used only on a miss. On an environment change
// read a fresh timestamp for the fields about to replace the cache.
func (d *dateState) uncachedLocal(env *date.Environment) float64 {
	if d.env != env {
		d.env = env
		return env.LocalTime(d.value)
	}
	return float64(d.local)
}

// The local timestamp fits in 55 signed bits, even at the TimeClip
// limits. Its top two bits are equal. A positive word with bit 62
// set instead holds the fields after the first local getter.
func (d *dateState) fields(env *date.Environment) (date.Fields, bool) {
	return cachedDateFields[struct{}](d, env)
}

func cachedDateFields[_ any](d *dateState, env *date.Environment) (date.Fields, bool) {
	// From the low end: milliseconds (10 bits), seconds (6),
	// minutes (6), hours (5), weekday (3), day (5), month (4),
	// signed year (20). Shift the year to the sign bit to extend it.
	const packed = int64(1) << 62
	word := d.local
	if word >= packed && d.env == env {
		return date.Fields{
			Year: word << 5 >> 44, Month: int(word>>35) & 15, Day: int(word>>30) & 31,
			Weekday: int(word>>27) & 7, Hour: int(word>>22) & 31, Minute: int(word>>16) & 63,
			Second: int(word>>10) & 63, Millisecond: int(word) & 1023,
		}, true
	}
	f, ok := d.readFields(env)
	if ok {
		d.local = packed | (f.Year&0xfffff)<<39 | int64(f.Month)<<35 | int64(f.Day)<<30 |
			int64(f.Weekday)<<27 | int64(f.Hour)<<22 | int64(f.Minute)<<16 |
			int64(f.Second)<<10 | int64(f.Millisecond)
	}
	return f, ok
}
