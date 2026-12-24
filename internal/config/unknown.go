package config

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
)

// UnknownKeys lists the keys in a config file's JSON that hv does not read:
// top-level keys, and keys inside each "agents" entry as agents.<name>.<key>.
// [Load] ignores them, as encoding/json does, so a misspelt key silently does
// nothing; `hv doctor` uses this to say so. raw must be valid JSON (Load is
// the check for that); an error here means it was not.
func UnknownKeys(raw []byte) ([]string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	known := jsonKeys(reflect.TypeFor[Config]())
	var out []string
	for k := range top {
		if !known[strings.ToLower(k)] {
			out = append(out, k)
		}
	}
	for k, a := range top {
		if strings.ToLower(k) != "agents" {
			continue
		}
		var defs map[string]map[string]json.RawMessage
		if json.Unmarshal(a, &defs) != nil {
			continue
		}
		agentKnown := jsonKeys(reflect.TypeFor[AgentConfig]())
		for name, def := range defs {
			for dk := range def {
				if !agentKnown[strings.ToLower(dk)] {
					out = append(out, k+"."+name+"."+dk)
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// jsonKeys is the set of JSON names a struct's fields decode from, lower-cased.
// encoding/json matches keys case-insensitively, so "Agent" sets the same
// field as "agent" and is not unknown.
func jsonKeys(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[strings.ToLower(name)] = true
	}
	return out
}
