package stack

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"go.yaml.in/yaml/v3"
)

// Marshal writes a document as YAML, its fields in the order its type gives
// them, as a person would: block style, each value plain where YAML reads it
// back as the same value.
func Marshal(document any) ([]byte, error) {
	text, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	var node yaml.Node
	if err := yaml.Unmarshal(text, &node); err != nil {
		return nil, err
	}
	var plain func(*yaml.Node)
	plain = func(n *yaml.Node) {
		n.Style = 0
		for _, inner := range n.Content {
			plain(inner)
		}
	}
	plain(&node)
	return encoded(&node)
}

// encoded: node as YAML text, in block style's two spaces.
func encoded(node *yaml.Node) ([]byte, error) {
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(node); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// SetScalar: text with the value at location — a path of field names to a
// scalar the document has — replaced by value, written as Marshal writes it,
// and every comment kept where it was. It is how a setting changes one field
// of a document a person edits.
func SetScalar(text []byte, location []string, value string) ([]byte, error) {
	return change(text, func(document *yaml.Node) error {
		node := document
		for _, field := range location {
			if node = fieldOf(node, field); node == nil {
				return fmt.Errorf("the document has no %s", pointer(location))
			}
		}
		if node.Kind != yaml.ScalarNode {
			return fmt.Errorf("%s is not a single value", pointer(location))
		}
		node.Value, node.Tag, node.Style = value, "", 0
		return nil
	})
}

// AddItem: text with item at the end of the list field of the document's spec,
// made when it has none, and every comment kept where it was.
func AddItem(text []byte, field string, item any) ([]byte, error) {
	added, err := Marshal(item)
	if err != nil {
		return nil, err
	}
	var node yaml.Node
	if err := yaml.Unmarshal(added, &node); err != nil {
		return nil, err
	}
	return change(text, func(document *yaml.Node) error {
		spec := fieldOf(document, "spec")
		if spec == nil || spec.Kind != yaml.MappingNode {
			return fmt.Errorf("the document has no %s", pointer([]string{"spec"}))
		}
		list := fieldOf(spec, field)
		if list == nil {
			list = &yaml.Node{Kind: yaml.SequenceNode}
			spec.Content = append(spec.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: field}, list)
		}
		if list.Kind != yaml.SequenceNode {
			return fmt.Errorf("%s is no list", pointer([]string{"spec", field}))
		}
		list.Style = 0
		list.Content = append(list.Content, node.Content[0])
		return nil
	})
}

// RemoveItem: text without the item called name of the list field of the
// document's spec, and without the list when that was its last; every other
// comment kept where it was.
func RemoveItem(text []byte, field, name string) ([]byte, error) {
	return change(text, func(document *yaml.Node) error {
		spec := fieldOf(document, "spec")
		list := fieldOf(spec, field)
		if list == nil || list.Kind != yaml.SequenceNode {
			return fmt.Errorf("the document has no %s", pointer([]string{"spec", field}))
		}
		kept := slices.DeleteFunc(slices.Clone(list.Content), func(item *yaml.Node) bool {
			called := fieldOf(item, "name")
			return called != nil && called.Value == name
		})
		if len(kept) == len(list.Content) {
			return fmt.Errorf("%s has no %q", pointer([]string{"spec", field}), name)
		}
		list.Content = kept
		if len(kept) == 0 {
			at := slices.Index(spec.Content, list)
			spec.Content = slices.Delete(spec.Content, at-1, at+1)
		}
		return nil
	})
}

// fieldOf: the value of node's field, nil when node is no mapping or has none.
func fieldOf(node *yaml.Node, field string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == field {
			return node.Content[i+1]
		}
	}
	return nil
}

// change: text with edit made of its one document, its comments kept.
func change(text []byte, edit func(document *yaml.Node) error) ([]byte, error) {
	var file yaml.Node
	if err := yaml.Unmarshal(text, &file); err != nil {
		return nil, fmt.Errorf("not YAML: %v", err)
	}
	if file.Kind != yaml.DocumentNode || len(file.Content) == 0 {
		return nil, fmt.Errorf("not a document")
	}
	if err := edit(file.Content[0]); err != nil {
		return nil, err
	}
	return encoded(&file)
}
