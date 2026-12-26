package jobstore

import (
	"reflect"
	"slices"
	"testing"
)

// Every entry of the size tables names a text that a job can send.
func TestSizesNameRealFields(t *testing.T) {
	seen, in := map[string]bool{}, map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		switch t.Kind() {
		case reflect.Slice, reflect.Pointer:
			walk(t.Elem())
		case reflect.Struct:
			if in[t] {
				return // a type may hold itself
			}
			in[t] = true
			for i := range t.NumField() {
				f := t.Field(i)
				if e := f.Type; e.Kind() == reflect.String || e.Kind() == reflect.Slice && e.Elem().Kind() == reflect.String {
					seen[t.String()+"."+f.Name] = true
				} else {
					walk(e)
				}
			}
		}
	}
	for name, m := range methods {
		fn := reflect.TypeOf(m.fn)
		for i := 2; i < fn.NumIn(); i++ {
			walk(fn.In(i))
		}
		for i := range argSizes[name] {
			if i+2 >= fn.NumIn() || fn.In(i+2).Kind() != reflect.String {
				t.Errorf("argument %d of %s is not a text", i, name)
			}
		}
	}
	for name := range argSizes {
		if !slices.Contains(MethodNames(), name) {
			t.Errorf("no method %s", name)
		}
	}
	for key := range fieldSizes {
		if !seen[key] {
			t.Errorf("no field %s", key)
		}
	}
}
