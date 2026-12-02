// Package filter compiles immutable, concurrency-safe CEL rule lists.
package filter

import (
	"fmt"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	exprpb "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
	"strings"
)

type Filter struct{ programs []cel.Program }

func validPointer(s string) bool {
	if s == "" {
		return true
	}
	if s[0] != '/' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '~' {
			i++
			if i == len(s) || (s[i] != '0' && s[i] != '1') {
				return false
			}
		}
	}
	return true
}

// Compile checks every expression at startup. No hidden CEL runtime cost limit is installed.
func Compile(flow string, expressions []string, maxBytes int) (*Filter, error) {
	if flow != "node" && flow != "event" {
		return nil, fmt.Errorf("unknown CEL flow %q", flow)
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("max expression bytes must be positive")
	}
	opts := []cel.EnvOption{cel.Variable("op", cel.StringType), cel.Variable("object", cel.DynType)}
	if flow == "node" {
		opts = append(opts, cel.Variable("old", cel.DynType), cel.Variable("new", cel.DynType), cel.Variable("changedPaths", cel.ListType(cel.StringType)),
			cel.Macros(cel.NewGlobalMacro("changed", 1, func(h cel.MacroExprHelper, _ *exprpb.Expr, args []*exprpb.Expr) (*exprpb.Expr, *cel.Error) {
				if c := args[0].GetConstExpr(); c != nil {
					if s, ok := c.ConstantKind.(*exprpb.Constant_StringValue); ok && !validPointer(s.StringValue) {
						return nil, h.NewError(args[0].Id, "invalid JSON Pointer")
					}
				}
				return h.GlobalCall("_node_changed", args[0], h.Ident("changedPaths")), nil
			})),
			cel.Function("_node_changed", cel.Overload("node_changed_string_paths", []*cel.Type{cel.StringType, cel.ListType(cel.StringType)}, cel.BoolType, cel.BinaryBinding(changed))))
	} else {
		for _, name := range []string{"event", "count", "delta", "baselineReason"} {
			typ := cel.DynType
			if name == "count" {
				typ = cel.IntType
			}
			if name == "baselineReason" {
				typ = cel.StringType
			}
			opts = append(opts, cel.Variable(name, typ))
		}
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, err
	}
	f := &Filter{}
	for i, s := range expressions {
		if strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("CEL %s[%d]: empty expression", flow, i)
		}
		if len(s) > maxBytes {
			return nil, fmt.Errorf("CEL %s[%d]: exceeds %d bytes", flow, i, maxBytes)
		}
		ast, issues := env.Compile(s)
		if issues != nil && issues.Err() != nil {
			return nil, fmt.Errorf("CEL %s[%d]: %w", flow, i, issues.Err())
		}
		if ast.OutputType() != cel.BoolType {
			return nil, fmt.Errorf("CEL %s[%d]: must return bool, got %s", flow, i, ast.OutputType())
		}
		p, err := env.Program(ast)
		if err != nil {
			return nil, err
		}
		f.programs = append(f.programs, p)
	}
	return f, nil
}
func changed(path, paths ref.Val) ref.Val {
	p, ok := path.(types.String)
	if !ok {
		return types.NewErr("changed path must be string")
	}
	s := string(p)
	if !validPointer(s) {
		return types.NewErr("invalid JSON Pointer %q", s)
	}
	list, ok := paths.(traits.Lister)
	if !ok {
		return types.NewErr("changedPaths must be list")
	}
	it := list.Iterator()
	for it.HasNext() == types.True {
		v := it.Next()
		p, ok := v.(types.String)
		if !ok {
			return types.NewErr("changedPaths member must be string")
		}
		q := string(p)
		if !validPointer(q) {
			return types.NewErr("invalid changedPaths JSON Pointer")
		}
		if q == "" || s == "" || q == s || strings.HasPrefix(q, s+"/") {
			return types.True
		}
	}
	return types.False
}

// Eval returns acceptance and the number of failed rules evaluated before the
// first match. Each call receives its own activation; callers must not mutate
// vars concurrently while Eval is reading it.
func (f *Filter) Eval(vars map[string]any) (bool, int) {
	if f == nil || len(f.programs) == 0 {
		return true, 0
	}
	errors := 0
	for _, p := range f.programs {
		v, _, err := p.Eval(vars)
		if err != nil || types.IsError(v) || types.IsUnknown(v) {
			errors++
			continue
		}
		if v == types.True {
			return true, errors
		}
		if v != types.False {
			errors++
		}
	}
	return false, errors
}
