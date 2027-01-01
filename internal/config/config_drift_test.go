package config

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Build the expected schema from the Go fields and an independent list of
// constraints. A new field must also have a compiled mutation below.
func TestConfigFieldsDrift(t *testing.T) {
	const (
		meta     = "meta"
		index    = "index_affecting"
		plan     = "plan_affecting"
		execOnly = "exec_only"
	)
	rules := map[string]struct{ class, mutation string }{
		"workspace":               {index, "workspace: true"},
		"version":                 {meta, "version: 1"},
		"files":                   {meta, "files: {}"},
		"deps":                    {meta, "deps: {}"},
		"tests":                   {meta, "tests: {}"},
		"files.global":            {plan, "files: {global: [file]}"},
		"files.ignore":            {plan, "files: {ignore: [file]}"},
		"files.default_ignore":    {plan, "files: {default_ignore: false}"},
		"deps.binaries":           {plan, "deps: {binaries: {./cmd: [./pkg]}}"},
		"deps.assets":             {plan, "deps: {assets: [{match: [file], packages: [./pkg]}]}"},
		"deps.assets.match":       {plan, "deps: {assets: [{match: [other], packages: [./pkg]}]}"},
		"deps.assets.packages":    {plan, "deps: {assets: [{match: [file], packages: [./other]}]}"},
		"tests.always_all":        {index, "tests: {always_all: [./pkg]}"},
		"tests.uncertain":         {index, "tests: {uncertain: [Drift]}"},
		"tests.default_uncertain": {index, "tests: {default_uncertain: false}"},
		"tests.spot_percent":      {plan, "tests: {spot_percent: 7}"},
		"tests.max_stale_commits": {plan, "tests: {max_stale_commits: 3}"},
		"tests.no_split":          {plan, "tests: {no_split: [./pkg]}"},
		"tests.retry":             {execOnly, "tests: {retry: 1}"},
		"tests.part":              {execOnly, "tests: {part: 3s}"},
		"tests.verdict_cache":     {execOnly, "tests: {verdict_cache: true}"},
		"tests.strict_wait":       {execOnly, "tests: {strict_wait: true}"},
	}
	decode := func(s string) *Config {
		t.Helper()
		c, err := DecodeBytes([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	const mod = "example.com/m"
	seen := map[string]bool{}
	var schema func(reflect.Type, string) map[string]any
	schema = func(typ reflect.Type, path string) map[string]any {
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		node := map[string]any{}
		switch typ.Kind() {
		case reflect.Struct:
			props := map[string]any{}
			node["type"], node["properties"], node["additionalProperties"] = "object", props, false
			if typ == reflect.TypeOf(AssetRule{}) {
				node["required"] = []string{"match", "packages"}
			}
			for i := range typ.NumField() {
				f := typ.Field(i)
				if !f.IsExported() {
					continue
				}
				name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
				jsonName, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				if name == "" || name != jsonName {
					t.Fatalf("inconsistent tags on %s", f.Name)
				}
				key := strings.TrimPrefix(path+"."+name, ".")
				rule, ok := rules[key]
				if !ok || seen[key] {
					t.Fatalf("unclassified or duplicate config field %s", key)
				}
				seen[key] = true
				before := Default()
				if strings.HasPrefix(key, "deps.assets.") {
					before = decode(rules["deps.assets"].mutation)
				}
				after := decode(rule.mutation)
				if (before.IndexDigest(mod) != after.IndexDigest(mod)) != (rule.class == index) {
					t.Errorf("%s violates %s IndexDigest policy", key, rule.class)
				}
				if (before.PlanDigest(mod) != after.PlanDigest(mod)) != (rule.class == index || rule.class == plan) {
					t.Errorf("%s violates %s PlanDigest policy", key, rule.class)
				}
				props[name] = schema(f.Type, key)
			}
		case reflect.Map:
			if typ.Key().Kind() != reflect.String {
				t.Fatalf("unexpected key type %s", typ)
			}
			node["type"], node["additionalProperties"] = "object", schema(typ.Elem(), path)
		case reflect.Slice:
			node["type"], node["items"] = "array", schema(typ.Elem(), path)
			if path == "deps.binaries" || strings.HasPrefix(path, "deps.assets.") {
				node["minItems"] = 1
			}
		case reflect.String:
			node["type"], node["minLength"] = "string", 1
		case reflect.Bool:
			node["type"] = "boolean"
			if path == "tests.verdict_cache" || path == "workspace" {
				node["default"] = false
			}
			if path == "files.default_ignore" || path == "tests.default_uncertain" {
				node["default"] = true
			}
		case reflect.Int:
			node["type"] = "integer"
			if path == "version" {
				node["const"] = CurrentVersion
			} else {
				node["minimum"], node["default"] = 0, 0
				if path == "tests.spot_percent" {
					node["maximum"] = 100
				}
				if path == "tests.max_stale_commits" {
					node["default"] = 20
				}
			}
		default:
			t.Fatalf("unsupported field %s: %s", path, typ)
		}
		return node
	}
	want, _ := json.Marshal(schema(reflect.TypeOf(Config{}), ""))
	for path := range rules {
		if !seen[path] {
			t.Errorf("obsolete classification %s", path)
		}
	}
	data, err := os.ReadFile("../../schemas/testtools.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var actual map[string]any
	if err := json.Unmarshal(data, &actual); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"$schema", "$id", "title"} {
		delete(actual, k)
	}
	var stripDescriptions func(map[string]any)
	stripDescriptions = func(node map[string]any) {
		delete(node, "description")
		for _, child := range node {
			if m, ok := child.(map[string]any); ok {
				stripDescriptions(m)
			}
		}
	}
	stripDescriptions(actual)
	got, _ := json.Marshal(actual)
	if string(want) != string(got) {
		t.Errorf("schema mismatch\nwant %s\ngot %s", want, got)
	}
	a := decode("tests: {always_all: [./a, ./b, ./a], uncertain: [Z, Z, A]}")
	b := decode("tests: {always_all: [example.com/m/b, ./a], uncertain: [A, Homun, Z], default_uncertain: false}")
	if a.IndexDigest(mod) != b.IndexDigest(mod) {
		t.Fatal("normalized index rules differ")
	}
}
