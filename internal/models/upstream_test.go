package models

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func validUpstreamIn() UpstreamIn {
	input := DefaultUpstreamIn()
	input.Name = "primary"
	input.BaseURL = "https://api.example.com"
	return input
}

// 代理按小写查找请求的思考强度，所以用其他大小写写成的表必须在存入时规整，否则
// 永远匹配不上。
func TestValidateNormalizesEffortMappingKeys(t *testing.T) {
	input := validUpstreamIn()
	input.EffortMappings = map[string]string{"  MAX  ": "  xhigh  "}

	if err := input.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := input.EffortMappings["max"]; got != "xhigh" {
		t.Errorf("effort mappings = %v, want max mapped to xhigh", input.EffortMappings)
	}
}

// 控制台每次保存都提交整张表，不能因为管理员有一行只填了一半，就拒绝表单的其余部分。
func TestValidateDropsHalfWrittenEffortMappings(t *testing.T) {
	input := validUpstreamIn()
	input.EffortMappings = map[string]string{"max": "xhigh", "high": "", "": "low"}

	if err := input.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(input.EffortMappings) != 1 || input.EffortMappings["max"] != "xhigh" {
		t.Errorf("effort mappings = %v, want only the complete entry", input.EffortMappings)
	}
}

func TestValidateRejectsUnusableEffortMappings(t *testing.T) {
	tooMany := map[string]string{}
	for index := range EffortMappingMaxEntries + 1 {
		tooMany[string(rune('a'+index%26))+string(rune('a'+index/26))] = "high"
	}

	for _, testCase := range []struct {
		name     string
		mappings map[string]string
	}{
		{"a value longer than the column expects",
			map[string]string{"max": "0123456789012345678901234567890123"}},
		{"a control character that would not survive the wire",
			map[string]string{"max": "xh\nigh"}},
		{"more entries than any provider has efforts", tooMany},
		{"two keys that normalize to the same effort",
			map[string]string{"MAX": "xhigh", "max": "high"}},
	} {
		input := validUpstreamIn()
		input.EffortMappings = testCase.mappings
		if err := input.Validate(); err == nil {
			t.Errorf("%s was accepted", testCase.name)
		}
	}
}

// 整体替换的更新里，每个字段要么必填，要么缺失时有明确含义。结构体新增了字段却
// 没放进任何一个列表的话，早于它的 PUT 请求每次都会把它填成默认值。
func TestEveryUpdateFieldIsClassified(t *testing.T) {
	var fields []string
	var collect func(reflect.Type)
	collect = func(kind reflect.Type) {
		for i := range kind.NumField() {
			field := kind.Field(i)
			if field.Anonymous {
				collect(field.Type)
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name != "" && name != "-" {
				fields = append(fields, name)
			}
		}
	}
	collect(reflect.TypeFor[UpstreamUpdate]())

	classified := slices.Concat(upstreamUpdateRequired, upstreamUpdateOptional)
	slices.Sort(fields)
	slices.Sort(classified)
	if !slices.Equal(fields, classified) {
		t.Errorf("fields %v, classified %v", fields, classified)
	}
}

// jsonFields 列出结构体的 json 字段名，内嵌结构体会摊平。
func jsonFields(kind reflect.Type) []string {
	var fields []string
	for i := range kind.NumField() {
		field := kind.Field(i)
		if field.Anonymous {
			fields = append(fields, jsonFields(field.Type)...)
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			fields = append(fields, name)
		}
	}
	return fields
}

// 令牌编辑的每个字段要么必填，要么缺失时有明确含义，原因与渠道相同。
func TestEveryTokenUpdateFieldIsClassified(t *testing.T) {
	fields := jsonFields(reflect.TypeFor[APITokenUpdateIn]())
	classified := slices.Concat(tokenUpdateRequired, tokenUpdateOptional)
	slices.Sort(fields)
	slices.Sort(classified)
	if !slices.Equal(fields, classified) {
		t.Errorf("fields %v, classified %v", fields, classified)
	}
}

func TestMissingTokenFieldsAcceptsNullOnlyWhereItMeansSomething(t *testing.T) {
	body := map[string]json.RawMessage{}
	for _, name := range tokenUpdateRequired {
		body[name] = json.RawMessage(`null`)
	}
	missing := MissingTokenFields(body)
	for _, name := range []string{"expires_at", "rate_limit"} {
		if slices.Contains(missing, name) {
			t.Errorf("%s may be null", name)
		}
	}
	for _, name := range []string{"group_id", "allowed_models", "name"} {
		if !slices.Contains(missing, name) {
			t.Errorf("a null %s was accepted", name)
		}
	}
}

func TestMissingUpstreamFieldsCountsNullAsMissing(t *testing.T) {
	body := map[string]json.RawMessage{}
	for _, name := range upstreamUpdateRequired {
		body[name] = json.RawMessage(`[]`)
	}
	if missing := MissingUpstreamFields(body); len(missing) != 0 {
		t.Fatalf("complete body reported missing %v", missing)
	}

	delete(body, "enabled")
	body["priority"] = json.RawMessage(`null`)
	body["rate_limit"] = json.RawMessage(`null`)
	if missing := MissingUpstreamFields(body); !slices.Equal(missing, []string{"priority", "enabled"}) {
		t.Errorf("missing = %v, want [priority enabled]: rate_limit may be null", missing)
	}
}
