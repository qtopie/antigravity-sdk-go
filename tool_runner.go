// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// This file is part of antigravity-sdk-go, a Go port of the Google Antigravity
// Python SDK (https://github.com/google-antigravity/antigravity-sdk-python), which is
// licensed under the Apache License 2.0. This port is an independent community
// contribution and is NOT affiliated with or endorsed by Google LLC.
//
// Original Python SDK: Copyright 2026 Google LLC, Apache-2.0 License.
package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

// ToolFunc is a function that can be executed as a tool.
// Supported parameter types are context.Context, *ToolContext, map[string]any,
// and structs (or pointers to structs) decoded from JSON arguments.
type ToolFunc any

// ToolDefinition pairs a ToolFunc with explicit metadata and optional JSON schemas.
type ToolDefinition struct {
	Name                 string
	Description          string
	Func                 ToolFunc
	ParametersJSONSchema string
	ResponseJSONSchema   string
	DeferLoading         bool
	ToolOutputTruncation *ToolOutputTruncationConfig
}

type registeredTool struct {
	def      ToolDefinition
	fnType   reflect.Type
	fnVal    reflect.Value
	ctxIdx   int // *ToolContext parameter index, or -1
	goCtxIdx int // context.Context parameter index, or -1
	argIdx   int // single data argument index, or -1
}

type ToolRunner struct {
	mu    sync.RWMutex
	tools map[string]*registeredTool
	order []string
	ctx   *ToolContext
}

func NewToolRunner() *ToolRunner {
	return &ToolRunner{
		tools: make(map[string]*registeredTool),
	}
}

// BuildToolRunner creates a ToolRunner from AgentConfig.Tools entries
// (ToolDefinition, *ToolDefinition, or bare ToolFunc values).
func BuildToolRunner(tools []any) (*ToolRunner, error) {
	r := NewToolRunner()
	for _, item := range tools {
		switch t := item.(type) {
		case ToolDefinition:
			if err := r.RegisterDefinition(t); err != nil {
				return nil, err
			}
		case *ToolDefinition:
			if t == nil {
				return nil, fmt.Errorf("nil *ToolDefinition in AgentConfig.Tools")
			}
			if err := r.RegisterDefinition(*t); err != nil {
				return nil, err
			}
		default:
			if err := r.Register(inferFuncName(t), t); err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}

func inferFuncName(fn any) string {
	if fn == nil {
		return ""
	}
	v := reflect.ValueOf(fn)
	if v.Kind() != reflect.Func {
		return ""
	}
	full := runtime.FuncForPC(v.Pointer()).Name()
	if idx := strings.LastIndex(full, "."); idx >= 0 && idx+1 < len(full) {
		name := full[idx+1:]
		name = strings.TrimSuffix(name, "-fm")
		return name
	}
	return full
}

func (r *ToolRunner) Register(name string, tool ToolFunc) error {
	return r.RegisterDefinition(ToolDefinition{Name: name, Func: tool})
}

func (r *ToolRunner) RegisterDefinition(def ToolDefinition) error {
	if def.Name == "" {
		return fmt.Errorf("tool name must not be empty")
	}
	if def.Func == nil {
		return fmt.Errorf("tool %q function must not be nil", def.Name)
	}
	v := reflect.ValueOf(def.Func)
	t := v.Type()
	if t.Kind() != reflect.Func {
		return fmt.Errorf("tool %q is not a function", def.Name)
	}

	rt := &registeredTool{
		def:      def,
		fnType:   t,
		fnVal:    v,
		ctxIdx:   -1,
		goCtxIdx: -1,
		argIdx:   -1,
	}

	goCtxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	toolCtxType := reflect.TypeOf(&ToolContext{})

	for i := 0; i < t.NumIn(); i++ {
		pt := t.In(i)
		switch {
		case pt == toolCtxType:
			if rt.ctxIdx >= 0 {
				return fmt.Errorf("tool %q has multiple *ToolContext parameters", def.Name)
			}
			rt.ctxIdx = i
		case pt.Implements(goCtxType):
			if rt.goCtxIdx >= 0 {
				return fmt.Errorf("tool %q has multiple context.Context parameters", def.Name)
			}
			rt.goCtxIdx = i
		default:
			if rt.argIdx >= 0 {
				return fmt.Errorf("tool %q has multiple data parameters; use a single struct or map[string]any", def.Name)
			}
			base := pt
			if base.Kind() == reflect.Ptr {
				base = base.Elem()
			}
			if base.Kind() != reflect.Struct && pt != reflect.TypeOf(map[string]any(nil)) {
				return fmt.Errorf("tool %q parameter %d has unsupported type %s (expected struct or map[string]any)", def.Name, i, pt)
			}
			rt.argIdx = i
		}
	}

	if rt.def.ParametersJSONSchema == "" {
		if rt.argIdx >= 0 {
			rt.def.ParametersJSONSchema = schemaForType(t.In(rt.argIdx))
		} else {
			rt.def.ParametersJSONSchema = `{"type":"object","properties":{}}`
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tools[def.Name]; ok {
		return fmt.Errorf("tool %q already registered", def.Name)
	}
	r.tools[def.Name] = rt
	r.order = append(r.order, def.Name)
	return nil
}

func (r *ToolRunner) SetContext(ctx *ToolContext) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctx = ctx
}

// ProtoTools returns proto.Tool definitions for all registered tools in registration order.
func (r *ToolRunner) ProtoTools() []*proto.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*proto.Tool, 0, len(r.order))
	for _, name := range r.order {
		rt := r.tools[name]
		b := proto.Tool_builder{
			Name:                 googleproto.String(rt.def.Name),
			Description:          googleproto.String(rt.def.Description),
			ParametersJsonSchema: googleproto.String(rt.def.ParametersJSONSchema),
		}
		if rt.def.ResponseJSONSchema != "" {
			b.ResponseJsonSchema = googleproto.String(rt.def.ResponseJSONSchema)
		}
		if rt.def.DeferLoading {
			b.DeferLoading = googleproto.Bool(true)
		}
		if rt.def.ToolOutputTruncation != nil {
			b.ToolOutputTruncation = buildToolOutputTruncationProto(rt.def.ToolOutputTruncation)
		}
		out = append(out, b.Build())
	}
	return out
}

func (r *ToolRunner) Execute(ctx context.Context, name string, args map[string]any) (any, error) {
	r.mu.RLock()
	rt, ok := r.tools[name]
	toolCtx := r.ctx
	r.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("tool %q not found", name)
	}

	in := make([]reflect.Value, rt.fnType.NumIn())
	if rt.ctxIdx >= 0 {
		in[rt.ctxIdx] = reflect.ValueOf(toolCtx)
	}
	if rt.goCtxIdx >= 0 {
		if ctx == nil {
			ctx = context.Background()
		}
		in[rt.goCtxIdx] = reflect.ValueOf(ctx)
	}
	if rt.argIdx >= 0 {
		argVal, err := bindToolArg(rt.fnType.In(rt.argIdx), args)
		if err != nil {
			return nil, fmt.Errorf("invalid arguments for tool %q: %w", name, err)
		}
		in[rt.argIdx] = argVal
	}

	results := rt.fnVal.Call(in)
	errType := reflect.TypeOf((*error)(nil)).Elem()

	switch len(results) {
	case 0:
		return nil, nil
	case 1:
		if rt.fnType.Out(0).Implements(errType) {
			if !results[0].IsNil() {
				return nil, results[0].Interface().(error)
			}
			return nil, nil
		}
		return results[0].Interface(), nil
	case 2:
		if !results[1].IsNil() {
			return results[0].Interface(), results[1].Interface().(error)
		}
		return results[0].Interface(), nil
	default:
		return nil, fmt.Errorf("tool %q returned %d values (expected 0, 1, or 2)", name, len(results))
	}
}

func bindToolArg(pt reflect.Type, args map[string]any) (reflect.Value, error) {
	if args == nil {
		args = map[string]any{}
	}
	if pt == reflect.TypeOf(map[string]any(nil)) {
		return reflect.ValueOf(args), nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return reflect.Value{}, err
	}
	if pt.Kind() == reflect.Ptr {
		ptr := reflect.New(pt.Elem())
		if err := json.Unmarshal(raw, ptr.Interface()); err != nil {
			return reflect.Value{}, err
		}
		return ptr, nil
	}
	ptr := reflect.New(pt)
	if err := json.Unmarshal(raw, ptr.Interface()); err != nil {
		return reflect.Value{}, err
	}
	return ptr.Elem(), nil
}

func schemaForType(t reflect.Type) string {
	if t == reflect.TypeOf(map[string]any(nil)) {
		return `{"type":"object","properties":{}}`
	}
	schema := typeToJSONSchema(t)
	b, err := json.Marshal(schema)
	if err != nil {
		return `{"type":"object","properties":{}}`
	}
	return string(b)
}

func typeToJSONSchema(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice, reflect.Array:
		return map[string]any{"type": "array", "items": typeToJSONSchema(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object"}
	case reflect.Struct:
		props := map[string]any{}
		var required []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			jsonTag := f.Tag.Get("json")
			if jsonTag == "-" {
				continue
			}
			name, opts, _ := strings.Cut(jsonTag, ",")
			if name == "" {
				name = f.Name
			}
			fs := typeToJSONSchema(f.Type)
			if desc := f.Tag.Get("desc"); desc != "" {
				fs["description"] = desc
			} else if desc := f.Tag.Get("description"); desc != "" {
				fs["description"] = desc
			}
			props[name] = fs
			omitempty := strings.Contains(opts, "omitempty")
			if !omitempty && f.Type.Kind() != reflect.Ptr {
				required = append(required, name)
			}
		}
		out := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			out["required"] = required
		}
		return out
	default:
		return map[string]any{}
	}
}

// toolResultToJSON serializes a Go tool return value for ToolResponse.ResponseJson.
func toolResultToJSON(result any) (string, error) {
	if result == nil {
		return "{}", nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		return trimmed, nil
	}
	wrapped, err := json.Marshal(map[string]any{"result": result})
	if err != nil {
		return "", err
	}
	return string(wrapped), nil
}

// ToolContext provides workspace and session information to tools.
type ToolContext struct {
	conn Connection
}

func NewToolContext(conn Connection) *ToolContext {
	return &ToolContext{conn: conn}
}
