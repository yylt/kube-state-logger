package output

import (
	"errors"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var errOversize = errors.New("encoded record exceeds limit")
var errValue = errors.New("unsupported JSON value")

type encoder struct {
	b   []byte
	max int
	err error
}

func (e *encoder) add(s string) {
	if e.err != nil {
		return
	}
	if len(s) > e.max-len(e.b) {
		e.err = errOversize
		return
	}
	e.b = append(e.b, s...)
}
func (e *encoder) quote(s string) {
	e.add("\"")
	for len(s) > 0 && e.err == nil {
		r, n := utf8.DecodeRuneInString(s)
		s = s[n:]
		switch r {
		case '"':
			e.add("\\\"")
		case '\\':
			e.add("\\\\")
		case '\n':
			e.add("\\n")
		case '\r':
			e.add("\\r")
		case '\t':
			e.add("\\t")
		case '\b':
			e.add("\\b")
		case '\f':
			e.add("\\f")
		default:
			if r < 32 {
				const hex = "0123456789abcdef"
				e.add("\\u00" + string([]byte{hex[r>>4], hex[r&15]}))
			} else {
				e.add(string(r))
			}
		}
	}
	e.add("\"")
}
func (e *encoder) value(v reflect.Value, depth int) {
	if e.err != nil {
		return
	}
	if depth > 64 {
		e.err = errValue
		return
	}
	if !v.IsValid() {
		e.add("null")
		return
	}
	if v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			e.add("null")
			return
		}
		e.value(v.Elem(), depth+1)
		return
	}
	if v.Type() == reflect.TypeOf(time.Time{}) {
		e.quote(v.Interface().(time.Time).Format(time.RFC3339Nano))
		return
	}
	switch v.Kind() {
	case reflect.String:
		e.quote(v.String())
	case reflect.Bool:
		e.add(strconv.FormatBool(v.Bool()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		e.add(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		e.add(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			e.err = errValue
			return
		}
		e.add(strconv.FormatFloat(f, 'g', -1, v.Type().Bits()))
	case reflect.Map:
		if v.IsNil() {
			e.add("null")
			return
		}
		if v.Type().Key().Kind() != reflect.String {
			e.err = errValue
			return
		}
		if v.Len() > e.max-len(e.b) {
			e.err = errOversize
			return
		}
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		e.add("{")
		for i, k := range keys {
			if e.err != nil {
				break
			}
			if i > 0 {
				e.add(",")
			}
			e.quote(k.String())
			e.add(":")
			e.value(v.MapIndex(k), depth+1)
		}
		e.add("}")
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			e.add("null")
			return
		}
		e.add("[")
		for i := 0; i < v.Len() && e.err == nil; i++ {
			if i > 0 {
				e.add(",")
			}
			e.value(v.Index(i), depth+1)
		}
		e.add("]")
	case reflect.Struct:
		// Record payloads use exported JSON-tagged fields; no arbitrary Marshaler is
		// invoked because it could allocate an unbounded temporary byte slice.
		type field struct {
			name string
			v    reflect.Value
		}
		fields := make([]field, 0, v.NumField())
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if f.PkgPath != "" {
				continue
			}
			tag := strings.Split(f.Tag.Get("json"), ",")
			if tag[0] == "-" {
				continue
			}
			name := tag[0]
			if name == "" {
				name = f.Name
			}
			skip := false
			for _, opt := range tag[1:] {
				if opt == "omitempty" && v.Field(i).IsZero() {
					skip = true
				}
			}
			if !skip {
				fields = append(fields, field{name, v.Field(i)})
			}
		}
		sort.Slice(fields, func(i, j int) bool { return fields[i].name < fields[j].name })
		e.add("{")
		for i, f := range fields {
			if i > 0 {
				e.add(",")
			}
			e.quote(f.name)
			e.add(":")
			e.value(f.v, depth+1)
		}
		e.add("}")
	default:
		e.err = errValue
	}
}

// Encode bounds the final UTF-8 line including newline. On oversize the
// reported lower bound is max+1, not a claimed exact encoding size.
func Encode(format string, record Record, max int) ([]byte, error) {
	if max <= 0 {
		return nil, errOversize
	}
	e := encoder{max: max}
	if format == "json" {
		e.value(reflect.ValueOf(record), 0)
	} else if format == "txt" {
		if len(record) > max {
			return nil, errOversize
		}
		keys := make([]string, 0, len(record))
		for k := range record {
			keys = append(keys, k)
		}
		rank := func(s string) int {
			switch s {
			case "timestamp":
				return 0
			case "kind":
				return 1
			case "object":
				return 2
			case "resourceVersion":
				return 3
			}
			return 4
		}
		sort.Slice(keys, func(i, j int) bool {
			a, b := rank(keys[i]), rank(keys[j])
			if a != b {
				return a < b
			}
			return keys[i] < keys[j]
		})
		for i, k := range keys {
			if e.err != nil {
				break
			}
			if i > 0 {
				e.add(" ")
			}
			if strings.ContainsAny(k, " =\n\r\t\"") {
				e.quote(k)
			} else {
				e.add(k)
			}
			e.add("=")
			e.value(reflect.ValueOf(record[k]), 0)
		}
	} else {
		return nil, errors.New("format must be json or txt")
	}
	e.add("\n")
	if e.err != nil {
		return nil, e.err
	}
	return e.b, nil
}
