package redisgo

import (
	"context"
	"errors"
	"fmt"
	"go/types"
	"iter"
	"reflect"
	"strings"
	"testing"
)

var zeroReceivers = []struct {
	typ           reflect.Type
	closed, value bool
}{
	{reflect.TypeFor[Client](), true, false}, {reflect.TypeFor[Conn](), true, false},
	{reflect.TypeFor[Pipeline](), true, true}, {reflect.TypeFor[Tx](), true, true},
	{reflect.TypeFor[Subscription](), true, false}, {reflect.TypeFor[Reply](), false, false},
	{reflect.TypeFor[Command](), false, true}, {reflect.TypeFor[Script](), false, false},
	{reflect.TypeFor[Seconds](), false, true}, {reflect.TypeFor[Milliseconds](), false, true}, {reflect.TypeFor[Optional[int]](), false, true},
	{reflect.TypeFor[RedisError](), false, true}, {reflect.TypeFor[ReplyType](), false, true},
	{reflect.TypeFor[DialFunc](), false, true}, {reflect.TypeFor[NetDialFunc](), false, true},
}

func TestZeroValues(t *testing.T) {
	src := loadSource(t)
	listed := map[string]bool{}
	for _, r := range zeroReceivers {
		listed[strings.TrimSuffix(r.typ.Name(), "[int]")] = true
	}
	for _, name := range src.pkg.Scope().Names() {
		if tn, ok := src.pkg.Scope().Lookup(name).(*types.TypeName); ok && tn.Exported() && !listed[name] {
			if _, isIface := tn.Type().Underlying().(*types.Interface); !isIface && types.NewMethodSet(types.NewPointer(tn.Type())).Len() != 0 {
				t.Errorf("%s has methods and is not in zeroReceivers", name)
			}
		}
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	defer func() { zeroCtx = context.Background() }()
	for _, zeroCtx = range []context.Context{context.Background(), ended} {
		for _, r := range zeroReceivers {
			kinds := []string{"zero"}
			if r.closed && !r.value {
				kinds = append(kinds, "nil")
			}
			for _, kind := range kinds {
				recv := reflect.New(r.typ)
				if r.value {
					recv = reflect.Zero(r.typ)
				} else if kind == "nil" {
					recv = reflect.Zero(reflect.PointerTo(r.typ))
				}
				for i := range recv.NumMethod() {
					name := recv.Type().Method(i).Name
					what := fmt.Sprintf("%s %s.%s, under %v", kind, strings.TrimSuffix(r.typ.Name(), "[int]"), name, zeroCtx)
					errs, panicked := callZero(recv.Method(i))
					if panicked != nil {
						t.Errorf("%s panics: %v", what, panicked)
						continue
					}
					if !r.closed {
						continue
					}
					for _, err := range errs {
						switch {
						case name == "Close":
							if err != nil {
								t.Errorf("%s: %v, want nil", what, err)
							}
						case !errors.Is(err, ErrClosed):
							t.Errorf("%s: %v, want ErrClosed", what, err)
						}
					}
				}
			}
		}
	}
}

func callZero(m reflect.Value) (errs []error, panicked any) {
	defer func() { panicked = recover() }()
	mt := m.Type()
	var args []reflect.Value
	for j := range mt.NumIn() {
		if mt.IsVariadic() && j == mt.NumIn()-1 {
			if elem := mt.In(j).Elem(); elem.Kind() == reflect.String || elem.Kind() == reflect.Interface && elem.NumMethod() == 0 {
				args = append(args, argFor(elem))
			}
			break
		}
		args = append(args, argFor(mt.In(j)))
	}
	for k, out := range m.Call(args) {
		switch {
		case mt.Out(k) == reflect.TypeFor[error]():
			err, _ := out.Interface().(error)
			errs = append(errs, err)
		case out.Type() == reflect.TypeFor[iter.Seq2[string, error]]():
			for _, err := range out.Interface().(iter.Seq2[string, error]) {
				errs = append(errs, err)
			}
		case out.Kind() == reflect.Func && out.Type().NumIn() == 1 && out.Type().In(0).Kind() == reflect.Func:
			out.Call([]reflect.Value{reflect.MakeFunc(out.Type().In(0), func(in []reflect.Value) []reflect.Value {
				err, _ := in[len(in)-1].Interface().(error)
				errs = append(errs, err)
				return []reflect.Value{reflect.ValueOf(false)}
			})})
		}
	}
	return errs, nil
}

// zeroCtx is the ctx that argFor passes.
var zeroCtx = context.Background()

// argFor returns an argument of type t that no call refuses.
func argFor(t reflect.Type) reflect.Value {
	switch t {
	case reflect.TypeFor[context.Context]():
		return reflect.ValueOf(&zeroCtx).Elem()
	case reflect.TypeFor[Command]():
		return reflect.ValueOf(Cmd("GET", "k"))
	case reflect.TypeFor[*Script]():
		return reflect.ValueOf(NewScript("return 1"))
	case reflect.TypeFor[[]string]():
		return reflect.ValueOf([]string{"k"})
	case reflect.TypeFor[string]():
		return reflect.ValueOf("k")
	case reflect.TypeFor[any]():
		return reflect.ValueOf(new(string))
	}
	if t.Kind() == reflect.Func {
		return reflect.MakeFunc(t, func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, t.NumOut())
			for k := range out {
				out[k] = reflect.Zero(t.Out(k))
			}
			return out
		})
	}
	return reflect.Zero(t)
}
