// 职责: 求解 chatgpt.com sentinel 的 Turnstile 挑战 token（dx 字段内置的小型指令 VM）。
// 关联文件:
//
//	llm/transformer/openai/codex/web_image.go
//	llm/transformer/openai/codex/web_image_pow.go
//
// 注意事项:
//
//	移植自 chatgpt2api utils/turnstile.py。dx 经 base64 解码后用 prepare 的 p token 做
//	XOR 得到指令队列；process_map 的键在 JSON 里是数值，Go 侧统一用 float64 作为 map key。
package codex

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"time"
)

type tsOrderedMap struct {
	keys   []string
	values map[string]any
}

func newTsOrderedMap() *tsOrderedMap {
	return &tsOrderedMap{values: map[string]any{}}
}

func (m *tsOrderedMap) add(key string, value any) {
	if _, ok := m.values[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.values[key] = value
}

var tsSpecialStrings = map[string]string{
	"window.Math":            "[object Math]",
	"window.Reflect":         "[object Reflect]",
	"window.performance":     "[object Performance]",
	"window.localStorage":    "[object Storage]",
	"window.Object":          "function Object() { [native code] }",
	"window.Reflect.set":     "function set() { [native code] }",
	"window.performance.now": "function () { [native code] }",
	"window.Object.create":   "function create() { [native code] }",
	"window.Object.keys":     "function keys() { [native code] }",
	"window.Math.random":     "function random() { [native code] }",
}

func tsToStr(value any) string {
	switch v := value.(type) {
	case nil:
		return "undefined"
	case string:
		if s, ok := tsSpecialStrings[v]; ok {
			return s
		}
		return v
	case float64:
		// Python str(float): integral values keep one decimal ("5.0").
		if v == math.Trunc(v) && math.Abs(v) < 1e15 {
			return fmt.Sprintf("%.1f", v)
		}
		return fmt.Sprintf("%v", v)
	case bool:
		if v {
			return "true"
		}
		return "false"
	case []any:
		allStr := true
		parts := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				allStr = false
				break
			}
			parts = append(parts, s)
		}
		if allStr {
			out := ""
			for i, p := range parts {
				if i > 0 {
					out += ","
				}
				out += p
			}
			return out
		}
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func tsXorString(text, key string) string {
	if key == "" {
		return text
	}
	out := []byte(text)
	kb := []byte(key)
	for i := range out {
		out[i] ^= kb[i%len(kb)]
	}
	return string(out)
}

type tsFunc func(args ...any)

// solveTurnstileToken interprets the dx instruction queue and returns the
// base64 challenge answer, or "" when it cannot be solved.
func solveTurnstileToken(dx, p string) string {
	decoded, err := base64.StdEncoding.DecodeString(dx)
	if err != nil {
		return ""
	}
	var tokenList []any
	if err := json.Unmarshal([]byte(tsXorString(string(decoded), p)), &tokenList); err != nil {
		return ""
	}

	processMap := map[float64]any{}
	startTime := time.Now()
	result := ""

	getValue := func(key any) any {
		if k, ok := key.(float64); ok {
			return processMap[k]
		}
		return nil
	}

	jsAbs := func(v any) float64 {
		f, ok := toFloat(v)
		if !ok {
			return 0
		}
		return math.Abs(f)
	}

	jsProp := func(obj, key any) any {
		switch o := obj.(type) {
		case *tsOrderedMap:
			return o.values[tsToStr(key)]
		case map[string]any:
			return o[tsToStr(key)]
		case map[float64]any:
			k, ok := toFloat(key)
			if !ok {
				k, ok = toFloat(tsToStr(key))
			}
			if !ok {
				return nil
			}
			return o[k]
		case []any:
			if k, ok := toFloat(key); ok {
				idx := int(k)
				if idx >= 0 && idx < len(o) {
					return o[idx]
				}
			}
			return nil
		case string:
			keyText := tsToStr(key)
			if keyText == "location" && o == "window.document" {
				return "https://chatgpt.com/"
			}
			if keyText != "" && keyText != "undefined" && keyText != "None" {
				return o + "." + keyText
			}
			return nil
		}
		return nil
	}

	var runQueue func(limit int)

	callTarget := func(target any, args []any) any {
		name, _ := target.(string)
		switch name {
		case "window.performance.now":
			elapsed := time.Since(startTime).Nanoseconds()
			return (float64(elapsed) + powRandFloat()) / 1e6
		case "window.Object.create":
			return newTsOrderedMap()
		case "window.Object.keys":
			if len(args) > 0 {
				switch a := args[0].(type) {
				case *tsOrderedMap:
					out := make([]any, 0, len(a.keys))
					for _, k := range a.keys {
						out = append(out, k)
					}
					return out
				case map[string]any:
					out := make([]any, 0, len(a))
					for k := range a {
						out = append(out, k)
					}
					return out
				case string:
					if a == "window.localStorage" {
						return []any{
							"STATSIG_LOCAL_STORAGE_INTERNAL_STORE_V4",
							"STATSIG_LOCAL_STORAGE_STABLE_ID",
							"client-correlated-secret",
							"oai/apps/capExpiresAt",
							"oai-did",
							"STATSIG_LOCAL_STORAGE_LOGGING_REQUEST",
							"UiState.isNavigationCollapsed.1",
						}
					}
				}
			}
			return nil
		case "window.Math.random":
			return powRandFloat()
		case "window.Reflect.set":
			if len(args) >= 3 {
				switch obj := args[0].(type) {
				case *tsOrderedMap:
					obj.add(tsToStr(args[1]), args[2])
					return true
				case map[string]any:
					obj[tsToStr(args[1])] = args[2]
					return true
				}
			}
			return false
		}
		if fn, ok := target.(tsFunc); ok {
			fn(args...)
		}
		return nil
	}

	runQueue = func(limit int) {
		if limit <= 0 {
			limit = 20000
		}
		steps := 0
		for {
			q, ok := processMap[9].([]any)
			if !ok || len(q) == 0 {
				return
			}
			steps++
			if steps > limit {
				return
			}
			token := q[0]
			processMap[9] = q[1:]
			list, ok := token.([]any)
			if !ok || len(list) == 0 {
				continue
			}
			fnIdx, ok := toFloat(list[0])
			if !ok {
				continue
			}
			fn, ok := processMap[fnIdx].(tsFunc)
			if !ok {
				continue
			}
			func() {
				defer func() { _ = recover() }()
				fn(list[1:]...)
			}()
		}
	}

	set := func(key, value any) {
		if k, ok := toFloat(key); ok {
			processMap[k] = value
		}
	}

	funcs := map[float64]tsFunc{
		1: func(args ...any) {
			set(args[0], tsXorString(tsToStr(getValue(args[0])), tsToStr(getValue(args[1]))))
		},
		2: func(args ...any) {
			set(args[0], args[1])
		},
		3: func(args ...any) {
			if s, ok := args[0].(string); ok {
				result = base64.StdEncoding.EncodeToString([]byte(s))
			}
		},
		5: func(args ...any) {
			current := getValue(args[0])
			incoming := getValue(args[1])
			switch c := current.(type) {
			case []any:
				set(args[0], append(append([]any{}, c...), incoming))
			default:
				switch current.(type) {
				case string, float64:
					set(args[0], tsToStr(current)+tsToStr(incoming))
					return
				}
				switch incoming.(type) {
				case string, float64:
					set(args[0], tsToStr(current)+tsToStr(incoming))
					return
				}
				set(args[0], "NaN")
			}
		},
		6: func(args ...any) {
			set(args[0], jsProp(getValue(args[1]), getValue(args[2])))
		},
		7: func(args ...any) {
			target := getValue(args[0])
			callArgs := make([]any, 0, len(args)-1)
			for _, a := range args[1:] {
				callArgs = append(callArgs, getValue(a))
			}
			callTarget(target, callArgs)
		},
		8: func(args ...any) {
			if k, ok := toFloat(args[1]); ok {
				set(args[0], processMap[k])
			}
		},
		11: func(args ...any) {
			set(args[0], nil)
		},
		12: func(args ...any) {
			if k, ok := toFloat(args[0]); ok {
				processMap[k] = processMap
			}
		},
		13: func(args ...any) {
			target := getValue(args[1])
			callArgs := make([]any, 0, len(args)-2)
			for _, a := range args[2:] {
				callArgs = append(callArgs, a)
			}
			defer func() {
				if r := recover(); r != nil {
					set(args[0], fmt.Sprintf("%v", r))
				}
			}()
			callTarget(target, callArgs)
		},
		14: func(args ...any) {
			var v any
			if s, ok := processMap[toFloatMust(args[1])].(string); ok && json.Unmarshal([]byte(s), &v) == nil {
				set(args[0], v)
			}
		},
		15: func(args ...any) {
			if b, err := json.Marshal(processMap[toFloatMust(args[1])]); err == nil {
				set(args[0], string(b))
			}
		},
		17: func(args ...any) {
			target := getValue(args[1])
			callArgs := make([]any, 0, len(args)-2)
			for _, a := range args[2:] {
				callArgs = append(callArgs, getValue(a))
			}
			set(args[0], callTarget(target, callArgs))
		},
		18: func(args ...any) {
			if decoded, err := base64.StdEncoding.DecodeString(tsToStr(getValue(args[0]))); err == nil {
				set(args[0], string(decoded))
			}
		},
		19: func(args ...any) {
			set(args[0], base64.StdEncoding.EncodeToString([]byte(tsToStr(getValue(args[0])))))
		},
		20: func(args ...any) {
			if getValue(args[0]) == getValue(args[1]) {
				if target, ok := getValue(args[2]).(tsFunc); ok {
					target(args[3:]...)
				}
			}
		},
		21: func(args ...any) {
			delta := float64(0)
			if a, okA := toFloat(getValue(args[0])); okA {
				if b, okB := toFloat(getValue(args[1])); okB {
					delta = a - b
				}
			}
			if math.Abs(delta) > jsAbs(getValue(args[2])) {
				if target, ok := getValue(args[3]).(tsFunc); ok {
					target(args[4:]...)
				}
			}
		},
		22: func(args ...any) {
			previous := processMap[9]
			if queue, ok := args[1].([]any); ok {
				processMap[9] = append([]any{}, queue...)
			}
			runQueue(20000)
			set(args[0], "None")
			processMap[9] = previous
		},
		23: func(args ...any) {
			if getValue(args[0]) != nil {
				if fn, ok := getValue(args[1]).(tsFunc); ok {
					fn(args[2:]...)
				}
			}
		},
		24: func(args ...any) {
			set(args[0], jsProp(getValue(args[1]), getValue(args[2])))
		},
		25: func(args ...any) {},
		26: func(args ...any) {},
		27: func(args ...any) {
			current := getValue(args[0])
			incoming := getValue(args[1])
			if c, ok := current.([]any); ok {
				for i, item := range c {
					if item == incoming {
						set(args[0], append(append([]any{}, c[:i]...), c[i+1:]...))
						return
					}
				}
				return
			}
			a, okA := toFloat(current)
			b, okB := toFloat(incoming)
			if okA && okB {
				set(args[0], a-b)
			} else {
				set(args[0], float64(0))
			}
		},
		28: func(args ...any) {},
		29: func(args ...any) {
			a, okA := toFloat(getValue(args[1]))
			b, okB := toFloat(getValue(args[2]))
			set(args[0], okA && okB && a < b)
		},
		30: func(args ...any) {
			isArray := false
			var captureKeys []any
			var queue []any
			if r, ok := args[3].([]any); len(args) > 3 && ok {
				isArray = true
				if n, okN := args[2].([]any); okN {
					captureKeys = n
				}
				queue = r
			} else {
				if n, okN := args[2].([]any); okN {
					queue = n
				}
			}
			var subroutine tsFunc = func(callArgs ...any) {
				previous := processMap[9]
				if isArray {
					for i, key := range captureKeys {
						if i < len(callArgs) {
							if k, ok := toFloat(key); ok {
								processMap[k] = callArgs[i]
							}
						}
					}
				}
				processMap[9] = append([]any{}, queue...)
				runQueue(20000)
				processMap[9] = previous
			}
			set(args[0], subroutine)
		},
		33: func(args ...any) {
			a, okA := toFloat(getValue(args[1]))
			b, okB := toFloat(getValue(args[2]))
			if okA && okB {
				set(args[0], a*b)
			} else {
				set(args[0], float64(0))
			}
		},
		34: func(args ...any) {
			set(args[0], getValue(args[1]))
		},
	}

	for idx, fn := range funcs {
		processMap[idx] = fn
	}
	processMap[9] = tokenList
	processMap[10] = "window"
	processMap[16] = p

	runQueue(20000)
	return result
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		var f float64
		if _, err := fmt.Sscanf(n, "%g", &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

func toFloatMust(v any) float64 {
	f, _ := toFloat(v)
	return f
}
