package contracts_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

type gmIndex struct {
	States []gmState `json:"states"`
}

type gmState struct {
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Params     map[string]string `json:"params"`
	Operations []gmOperation     `json:"operations"`
}

type gmOperation struct {
	OperationID string            `json:"operationId"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Query       map[string]any    `json:"query"`
	Headers     map[string]string `json:"headers"`
	Body        json.RawMessage   `json:"body"`
	Status      int               `json:"status"`
	File        *string           `json:"file"`
	Frozen      struct {
		ListFilteredTo *string `json:"listFilteredTo"`
	} `json:"frozen"`
}

// orderedObj preserves JSON object member order so UUIDs are numbered in the
// exact wire order Jackson's JsonNode walks them in Java's Freezer.
type orderedObj struct {
	keys []string
	vals map[string]any
}

func parseOrderedJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	return decodeOrderedValue(dec)
}

func decodeOrderedValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch d := tok.(type) {
	case json.Delim:
		switch d {
		case '{':
			obj := &orderedObj{vals: map[string]any{}}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k := kt.(string)
				v, err := decodeOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				obj.keys = append(obj.keys, k)
				obj.vals[k] = v
			}
			_, err := dec.Token() // '}'
			return obj, err
		case '[':
			var arr []any
			for dec.More() {
				v, err := decodeOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			_, err := dec.Token() // ']'
			if arr == nil {
				arr = []any{}
			}
			return arr, err
		}
	}
	return tok, nil
}

func toPlainJSON(v any) any {
	switch x := v.(type) {
	case *orderedObj:
		m := make(map[string]any, len(x.vals))
		for k, val := range x.vals {
			m[k] = toPlainJSON(val)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toPlainJSON(e)
		}
		return out
	default:
		return v
	}
}

var (
	reGMTemplateParam = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)
	reGMUUID          = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	reGMWhoUUID       = regexp.MustCompile(`^` + reGMUUID.String() + `$`)
	reGMFrozenID      = regexp.MustCompile(`^00000000-0000-4000-8000-([0-9a-f]{12})$`)
	reGMInstant       = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})`)
)

// javaFreezer mirrors qits-maintenance-service's Java Freezer rules exactly:
// freezes UUIDs (numbered stably from committed index params and then in wire
// JSON field order) and RFC3339 instants to 2026-01-01T00:00:00Z, leaving
// 40-hex git SHAs literal so golden-masters/ is verified 100% unchanged (AC #1).
type javaFreezer struct {
	ids     map[string]string
	highest int
}

func newJavaFreezer() *javaFreezer {
	return &javaFreezer{ids: map[string]string{}}
}

func (f *javaFreezer) frozenID(n int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", n)
}

func (f *javaFreezer) taken(v string) bool {
	for _, x := range f.ids {
		if x == v {
			return true
		}
	}
	return false
}

func (f *javaFreezer) seed(params, committed map[string]string) {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !reGMWhoUUID.MatchString(params[k]) {
			continue
		}
		m := reGMFrozenID.FindStringSubmatch(committed[k])
		if m == nil {
			continue
		}
		n, err := strconv.ParseInt(m[1], 16, 64)
		if err != nil || n <= 0 {
			continue
		}
		id := strings.ToLower(params[k])
		if f.ids[id] != "" || f.taken(f.frozenID(int(n))) {
			continue
		}
		f.ids[id] = f.frozenID(int(n))
		if int(n) > f.highest {
			f.highest = int(n)
		}
	}
	for _, k := range keys {
		f.freezeText(params[k])
	}
}

func (f *javaFreezer) freezeText(s string) string {
	s = reGMUUID.ReplaceAllStringFunc(s, func(id string) string {
		id = strings.ToLower(id)
		if v, ok := f.ids[id]; ok {
			return v
		}
		f.highest++
		f.ids[id] = f.frozenID(f.highest)
		return f.ids[id]
	})
	s = reGMInstant.ReplaceAllString(s, "2026-01-01T00:00:00Z")
	return s
}

func (f *javaFreezer) freezeValue(v any) any {
	switch x := v.(type) {
	case string:
		return f.freezeText(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = f.freezeValue(e)
		}
		return out
	case *orderedObj:
		out := make(map[string]any, len(x.keys))
		for _, k := range x.keys {
			out[k] = f.freezeValue(x.vals[k])
		}
		return out
	default:
		return v
	}
}

func filterGMList(t *testing.T, v any, path string, params map[string]string) any {
	t.Helper()
	values := make([]string, 0, len(params))
	for _, p := range params {
		if p != "" {
			values = append(values, p)
		}
	}
	keepSlice := func(list []any) []any {
		kept := []any{}
		for _, e := range list {
			raw, _ := json.Marshal(toPlainJSON(e))
			for _, p := range values {
				if bytes.Contains(raw, []byte(p)) {
					kept = append(kept, e)
					break
				}
			}
		}
		return kept
	}
	if path == "$" {
		list, ok := v.([]any)
		if !ok {
			t.Fatalf("listFilteredTo $ expected root array, got %T", v)
		}
		return keepSlice(list)
	}
	if !strings.HasPrefix(path, "$.") {
		t.Fatalf("unsupported listFilteredTo path: %s", path)
	}
	parts := strings.Split(path[2:], ".")
	cur := v
	for _, p := range parts[:len(parts)-1] {
		o, ok := cur.(*orderedObj)
		if !ok {
			t.Fatalf("listFilteredTo %s expected object at %s", path, p)
		}
		cur = o.vals[p]
	}
	o, ok := cur.(*orderedObj)
	if !ok {
		t.Fatalf("listFilteredTo %s expected parent object", path)
	}
	leaf := parts[len(parts)-1]
	list, ok := o.vals[leaf].([]any)
	if !ok {
		t.Fatalf("listFilteredTo %s expected array at %s", path, leaf)
	}
	o.vals[leaf] = keepSlice(list)
	return v
}

// TestGoldenMasters replays all 37 provider states and every recorded interaction
// in golden-masters/index.json against qits-maintenance-goservice, asserting
// exact frozen JSON equality against the unchanged Java golden masters (AC #1).
func TestGoldenMasters(t *testing.T) {
	env, s, prepare := start(t)
	handlers := s.handlers()

	gmDir := filepath.Join("..", "..", "golden-masters")
	rawIdx, err := os.ReadFile(filepath.Join(gmDir, "index.json"))
	if err != nil {
		t.Fatalf("read golden-masters/index.json: %v", err)
	}
	var idx gmIndex
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		t.Fatalf("parse golden-masters/index.json: %v", err)
	}

	replayed := 0
	for _, gs := range idx.States {
		setupFn, ok := handlers[gs.Name]
		if !ok {
			t.Errorf("missing provider state handler for %q", gs.Name)
			continue
		}
		for _, op := range gs.Operations {
			replayed++
			op := op
			gs := gs
			t.Run(gs.Slug+"/"+op.OperationID, func(t *testing.T) {
				s.t = t
				env.Reset(t)
				rawParams := setupFn()
				params := make(map[string]string, len(rawParams))
				for k, v := range rawParams {
					params[k] = fmt.Sprint(v)
				}

				expand := func(str string) string {
					return reGMTemplateParam.ReplaceAllStringFunc(str, func(m string) string {
						key := m[1 : len(m)-1]
						v, exists := params[key]
						if !exists {
							t.Fatalf("%s references {%s} not returned by state %q", str, key, gs.Name)
						}
						return v
					})
				}

				fr := newJavaFreezer()
				fr.seed(params, gs.Params)
				frozenParams := make(map[string]string, len(params))
				for k, v := range params {
					frozenParams[k] = fr.freezeText(v)
				}
				if !reflect.DeepEqual(frozenParams, gs.Params) {
					t.Errorf("state %q params frozen = %v, want %v", gs.Name, frozenParams, gs.Params)
				}

				target := env.URL + expand(op.Path)
				if len(op.Query) > 0 {
					q := url.Values{}
					for k, rawV := range op.Query {
						switch tv := rawV.(type) {
						case string:
							q.Add(k, expand(tv))
						case []any:
							for _, e := range tv {
								q.Add(k, expand(fmt.Sprint(e)))
							}
						}
					}
					target += "?" + q.Encode()
				}

				var bodyReader io.Reader
				contentType := ""
				if len(op.Body) > 0 && string(op.Body) != "null" {
					expanded := reGMTemplateParam.ReplaceAllStringFunc(string(op.Body), func(m string) string {
						key := m[1 : len(m)-1]
						if v, exists := params[key]; exists {
							return v
						}
						return m
					})
					bodyReader = strings.NewReader(expanded)
					contentType = "application/json"
				}

				req, err := http.NewRequestWithContext(t.Context(), op.Method, target, bodyReader)
				if err != nil {
					t.Fatalf("new request: %v", err)
				}
				if contentType != "" {
					req.Header.Set("Content-Type", contentType)
				}
				prepare(req)
				for k, v := range op.Headers {
					req.Header.Set(k, expand(v))
				}

				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("do %s %s: %v", op.Method, op.Path, err)
				}
				gotRaw, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					t.Fatalf("read body: %v", err)
				}

				if resp.StatusCode != op.Status {
					t.Fatalf("%s %s in %q: status = %d, want %d; body = %s",
						op.Method, op.Path, gs.Name, resp.StatusCode, op.Status, string(gotRaw))
				}

				if op.File == nil || *op.File == "" {
					return
				}

				var gotVal any
				if len(bytes.TrimSpace(gotRaw)) > 0 {
					if gotVal, err = parseOrderedJSON(gotRaw); err != nil {
						t.Fatalf("unmarshal response JSON: %v (raw: %s)", err, string(gotRaw))
					}
					if op.Frozen.ListFilteredTo != nil && *op.Frozen.ListFilteredTo != "" {
						gotVal = filterGMList(t, gotVal, *op.Frozen.ListFilteredTo, params)
					}
				}
				gotFrozen := fr.freezeValue(gotVal)

				wantRaw, err := os.ReadFile(filepath.Join(gmDir, filepath.FromSlash(*op.File)))
				if err != nil {
					t.Fatalf("read golden file %s: %v", *op.File, err)
				}
				var wantVal any
				if err := json.Unmarshal(wantRaw, &wantVal); err != nil {
					t.Fatalf("unmarshal golden file %s: %v", *op.File, err)
				}

				if !reflect.DeepEqual(wantVal, gotFrozen) {
					wantPretty, _ := json.MarshalIndent(wantVal, "", "  ")
					gotPretty, _ := json.MarshalIndent(gotFrozen, "", "  ")
					t.Errorf("golden-masters/%s mismatch:\n--- want ---\n%s\n--- got ---\n%s",
						*op.File, string(wantPretty), string(gotPretty))
				}
			})
		}
	}
	if replayed == 0 {
		t.Fatal("replayed 0 golden master interactions")
	}
	t.Logf("replayed %d golden master interactions across %d states", replayed, len(idx.States))
}
