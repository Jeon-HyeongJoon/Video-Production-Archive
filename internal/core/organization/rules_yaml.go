package organization

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"

	"go.yaml.in/yaml/v3"
)

// All fields in the v4 document are required. Check the YAML nodes against
// the same tagged structs used for decoding, so errors retain their paths and
// the decoder cannot silently coerce nulls, fractional numbers or text clues.
func (groups clueGroups) checkDocument(node *yaml.Node) error {
	return groups.checkValue(node, "", reflect.TypeFor[ruleDocument]())
}

func (groups clueGroups) checkValue(node *yaml.Node, path string, target reflect.Type) error {
	switch target.Kind() {
	case reflect.Struct, reflect.Map:
		if node.Kind != yaml.MappingNode || node.ShortTag() != "!!map" {
			return ruleTypeError(node, path, "하위 키와 값을 입력하세요")
		}
		return groups.checkFields(node, path, target)
	case reflect.Slice:
		if node.Kind != yaml.SequenceNode || node.ShortTag() != "!!seq" {
			return ruleTypeError(node, path, "문자열 목록을 입력하세요. 단서가 없으면 []를 쓰세요")
		}
		for i, item := range node.Content {
			if item.Kind != yaml.ScalarNode || item.ShortTag() != "!!str" {
				return ruleTypeError(item, fmt.Sprintf("%s[%d]", path, i), "단서를 따옴표로 감싼 문자열로 입력하세요")
			}
		}
	case reflect.String:
		// The only scalar text field is render.vj_mode.
		if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" {
			return ruleTypeError(node, path, "merge_verified 또는 individual을 입력하세요")
		}
	default:
		if node.Kind == yaml.ScalarNode && node.ShortTag() == "!!int" {
			if err := node.Decode(reflect.New(target).Interface()); err == nil {
				return nil
			}
		}
		switch path {
		case "version":
			return ruleTypeError(node, path, fmt.Sprintf("정수 %d를 입력하세요", DrivePolicyVersion))
		case "render.vj_kbps", "render.recording_kbps":
			return ruleTypeError(node, path, "따옴표 없이 6000 또는 20000을 입력하세요 (kbps)")
		default:
			return ruleTypeError(node, path, fmt.Sprintf("따옴표 없이 %d비트 범위의 정수를 입력하세요", target.Bits()))
		}
	}
	return nil
}

func (groups clueGroups) checkFields(node *yaml.Node, path string, target reflect.Type) error {
	fields := map[string]reflect.Type{}
	if target.Kind() == reflect.Map {
		for name := range groups {
			fields[name] = target.Elem()
		}
	} else {
		for i := 0; i < target.NumField(); i++ {
			field := target.Field(i)
			fields[field.Tag.Get("yaml")] = field.Type
		}
	}
	prefix := path
	if prefix != "" {
		prefix += "."
	}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
			return ruleTypeError(key, path, "기본 정책에 있는 문자열 키를 사용하세요")
		}
		name := prefix + key.Value
		fieldType, exists := fields[key.Value]
		if !exists {
			return fmt.Errorf("%d행 %s 키를 인식할 수 없습니다. 기본 정책에서 키 이름과 들여쓰기를 확인하세요", key.Line, name)
		}
		if fieldType == nil {
			return fmt.Errorf("%d행 %s 키가 중복됩니다. 한 곳에만 입력하세요", key.Line, name)
		}
		if err := groups.checkValue(value, name, fieldType); err != nil {
			return err
		}
		fields[key.Value] = nil
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if fieldType := fields[key]; fieldType != nil {
			if fieldType.Kind() == reflect.Slice {
				return fmt.Errorf("%s%s 키가 없습니다. 단서가 없으면 []를 입력하세요", prefix, key)
			}
			return fmt.Errorf("%s%s 키가 없습니다. 기본 정책에서 이 항목을 복사하세요", prefix, key)
		}
	}
	return nil
}

func ruleTypeError(node *yaml.Node, path, correction string) error {
	if path == "" {
		path = "분류 규칙 문서"
	}
	value := node.Value
	switch node.Kind {
	case yaml.MappingNode:
		value = "키·값 묶음"
	case yaml.SequenceNode:
		value = "목록"
	case yaml.AliasNode:
		value = "*" + node.Value
	case yaml.ScalarNode:
		if node.ShortTag() == "!!str" {
			value = strconv.Quote(value)
		} else if value == "" && node.ShortTag() == "!!null" {
			value = "null"
		}
	}
	if node.Style&yaml.TaggedStyle != 0 {
		value = node.ShortTag() + " " + value
	}
	return fmt.Errorf("%d행 %s = %s. %s", node.Line, path, value, correction)
}
