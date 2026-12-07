// SPDX-License-Identifier: Apache-2.0

package projection

import (
	"reflect"
	"strings"
	"testing"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
	"github.com/getkin/kin-openapi/openapi3"
)

// ref builds an unresolved $ref SchemaRef.
func ref(name string) *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Ref: refPrefix + name}
}

// val wraps a schema value in a SchemaRef, as the encoder does for inline branches.
func val(s *openapi3.Schema) *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Value: s}
}

func docWithSchema(name string, s *openapi3.Schema) *openapi3.T {
	return &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{name: val(s)}}}
}

// evidenceShapeOneOf reproduces the encoder's rendering of `Evidence & (A | B)`
// where A requires "payload" and B requires "source": each branch is wrapped
// in an allOf with a `not: {anyOf: [<other branch>]}` exclusivity clause.
func evidenceShapeOneOf() *openapi3.Schema {
	sourceBranch := &openapi3.Schema{
		Properties: openapi3.Schemas{"source": ref("EvidenceMapping")},
		Required:   []string{"source"},
	}
	payloadBranch := &openapi3.Schema{Required: []string{"payload"}}
	return &openapi3.Schema{
		OneOf: openapi3.SchemaRefs{
			val(&openapi3.Schema{
				AllOf: openapi3.SchemaRefs{
					val(payloadBranch),
					val(&openapi3.Schema{Not: val(&openapi3.Schema{AnyOf: openapi3.SchemaRefs{val(sourceBranch)}})}),
				},
			}),
			val(&openapi3.Schema{
				AllOf: openapi3.SchemaRefs{
					val(sourceBranch),
					val(&openapi3.Schema{Not: val(&openapi3.Schema{AnyOf: openapi3.SchemaRefs{val(payloadBranch)}})}),
				},
			}),
		},
	}
}

// mappingShapeOneOf reproduces the encoder's rendering for a rule where one
// branch is plain (no `not`) and the other carries the exclusivity `not`.
func mappingShapeOneOf() *openapi3.Schema {
	noMatchBranch := &openapi3.Schema{
		Properties: openapi3.Schemas{"relationship": val(&openapi3.Schema{Type: &openapi3.Types{"string"}, Enum: []any{"no-match"}})},
		Required:   []string{"relationship"},
	}
	targetsBranch := &openapi3.Schema{
		Properties: openapi3.Schemas{"targets": val(&openapi3.Schema{Type: &openapi3.Types{"array"}, Items: ref("MappingTarget")})},
		Required:   []string{"targets"},
	}
	return &openapi3.Schema{
		OneOf: openapi3.SchemaRefs{
			val(noMatchBranch),
			val(&openapi3.Schema{
				AllOf: openapi3.SchemaRefs{
					val(targetsBranch),
					val(&openapi3.Schema{Not: val(&openapi3.Schema{AnyOf: openapi3.SchemaRefs{val(noMatchBranch)}})}),
				},
			}),
		},
	}
}

func TestUnwrapTupleItems(t *testing.T) {
	doc := map[string]any{
		"components": map[string]any{"schemas": map[string]any{
			"A": map[string]any{"properties": map[string]any{
				"xs": map[string]any{
					"type":     "array",
					"minItems": float64(1),
					"items":    []any{map[string]any{"$ref": "#/components/schemas/B"}},
				},
			}},
		}},
	}
	if err := unwrapTupleItems(doc); err != nil {
		t.Fatal(err)
	}
	xs := doc["components"].(map[string]any)["schemas"].(map[string]any)["A"].(map[string]any)["properties"].(map[string]any)["xs"].(map[string]any)
	want := map[string]any{"$ref": "#/components/schemas/B"}
	if !reflect.DeepEqual(xs["items"], want) {
		t.Errorf("items = %#v, want %#v", xs["items"], want)
	}
	if xs["minItems"] != float64(1) {
		t.Errorf("minItems lost: %#v", xs["minItems"])
	}
}

// A multi-element tuple is a per-item schema, which OpenAPI cannot express.
// Fail rather than silently keeping the first entry.
func TestUnwrapTupleItemsRejectsMultiElement(t *testing.T) {
	doc := map[string]any{
		"components": map[string]any{"schemas": map[string]any{
			"A": map[string]any{"properties": map[string]any{
				"xs": map[string]any{"items": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "integer"},
				}},
			}},
		}},
	}
	if err := unwrapTupleItems(doc); err == nil {
		t.Error("expected an error for a multi-element tuple, got nil")
	}
}

func TestInclusiveRequiredDisjunctionsTypedEvidenceShape(t *testing.T) {
	doc := docWithSchema("Item", evidenceShapeOneOf())
	if err := inclusiveRequiredDisjunctionsTyped(doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Components.Schemas["Item"].Value
	if len(s.OneOf) != 0 {
		t.Errorf("OneOf survived: %#v", s.OneOf)
	}
	if len(s.AnyOf) != 2 {
		t.Fatalf("AnyOf = %d branches, want 2: %#v", len(s.AnyOf), s.AnyOf)
	}
	for _, branch := range s.AnyOf {
		if len(branch.Value.AllOf) != 0 {
			t.Errorf("branch retained its exclusivity allOf wrapper: %#v", branch.Value)
		}
		if branch.Value.Not != nil {
			t.Errorf("branch retained its exclusivity not clause: %#v", branch.Value)
		}
	}
	if !slicesContainString(s.AnyOf[0].Value.Required, "payload") {
		t.Errorf("first branch lost its required:[payload]: %#v", s.AnyOf[0].Value)
	}
	if !slicesContainString(s.AnyOf[1].Value.Required, "source") {
		t.Errorf("second branch lost its required:[source]: %#v", s.AnyOf[1].Value)
	}
}

func TestInclusiveRequiredDisjunctionsTypedMappingShape(t *testing.T) {
	doc := docWithSchema("Item", mappingShapeOneOf())
	if err := inclusiveRequiredDisjunctionsTyped(doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Components.Schemas["Item"].Value
	if len(s.OneOf) != 0 {
		t.Errorf("OneOf survived: %#v", s.OneOf)
	}
	if len(s.AnyOf) != 2 {
		t.Fatalf("AnyOf = %d branches, want 2: %#v", len(s.AnyOf), s.AnyOf)
	}
	if !slicesContainString(s.AnyOf[0].Value.Required, "relationship") {
		t.Errorf("first branch lost its required:[relationship]: %#v", s.AnyOf[0].Value)
	}
	if s.AnyOf[1].Value.Not != nil || len(s.AnyOf[1].Value.AllOf) != 0 {
		t.Errorf("second branch retained its exclusivity wrapper: %#v", s.AnyOf[1].Value)
	}
	if !slicesContainString(s.AnyOf[1].Value.Required, "targets") {
		t.Errorf("second branch lost its required:[targets]: %#v", s.AnyOf[1].Value)
	}
}

// A oneOf without the encoder's not:{anyOf} exclusivity signature is a
// genuine closed disjunction (e.g. an open enum with untyped extension
// values) and must be left untouched.
func TestInclusiveRequiredDisjunctionsTypedLeavesPlainOneOfAlone(t *testing.T) {
	plain := &openapi3.Schema{
		OneOf: openapi3.SchemaRefs{
			val(&openapi3.Schema{Required: []string{"a"}}),
			val(&openapi3.Schema{Required: []string{"b"}}),
		},
	}
	doc := docWithSchema("Item", plain)
	if err := inclusiveRequiredDisjunctionsTyped(doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Components.Schemas["Item"].Value
	if len(s.OneOf) != 2 {
		t.Fatalf("OneOf was rewritten: %#v", s.OneOf)
	}
	if len(s.AnyOf) != 0 {
		t.Errorf("AnyOf unexpectedly populated: %#v", s.AnyOf)
	}
}

func slicesContainString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// The encoder places the extra constraints of `#Base & {...}` in an inline
// allOf branch, not on the helper itself. A requirement there that the base
// lacks must block the collapse rather than vanish with the helper.
func TestTypedPassthroughBaseRejectsInlineAllOfRequired(t *testing.T) {
	schemas := openapi3.Schemas{
		"Base": val(&openapi3.Schema{Properties: openapi3.Schemas{"id": val(&openapi3.Schema{Type: &openapi3.Types{"string"}})}}),
	}
	helper := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
		ref("Base"),
		val(&openapi3.Schema{Required: []string{"foo"}}),
	}}
	_, err := typedPassthroughBase("_X", helper, schemas)
	if err == nil || !strings.Contains(err.Error(), `"foo"`) {
		t.Fatalf("err = %v, want an error naming the dropped requirement foo", err)
	}
}

func TestTypedPassthroughBaseRejectsInlineAllOfProperty(t *testing.T) {
	schemas := openapi3.Schemas{
		"Base": val(&openapi3.Schema{Properties: openapi3.Schemas{"id": val(&openapi3.Schema{Type: &openapi3.Types{"string"}})}}),
	}
	helper := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
		ref("Base"),
		val(&openapi3.Schema{Properties: openapi3.Schemas{"id": val(&openapi3.Schema{Type: &openapi3.Types{"string"}, MinLength: 3})}}),
	}}
	_, err := typedPassthroughBase("_X", helper, schemas)
	if err == nil || !strings.Contains(err.Error(), "_X.id") {
		t.Fatalf("err = %v, want an error naming the narrowed property _X.id", err)
	}
}

// A requirement the base itself carries in an inline branch is not new, so it
// must not block the collapse.
func TestTypedPassthroughBaseAcceptsRequirementFromBaseInlineAllOf(t *testing.T) {
	schemas := openapi3.Schemas{
		"Base": val(&openapi3.Schema{AllOf: openapi3.SchemaRefs{
			val(&openapi3.Schema{Required: []string{"id"}}),
		}}),
	}
	helper := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
		ref("Base"),
		val(&openapi3.Schema{Required: []string{"id"}}),
	}}
	got, err := typedPassthroughBase("_X", helper, schemas)
	if err != nil {
		t.Fatal(err)
	}
	if got != "Base" {
		t.Errorf("base = %q, want Base", got)
	}
}

// TestRestoreRefDescriptionsAppliesDeprecations verifies that @deprecated attributes
// (both bare and with reasons) reach the projected OpenAPI schema properties,
// for both inline properties and wrapped $ref properties.
func TestRestoreRefDescriptionsAppliesDeprecations(t *testing.T) {
	doc := &openapi3.T{
		Components: &openapi3.Components{
			Schemas: openapi3.Schemas{
				"Widget": val(&openapi3.Schema{
					Properties: openapi3.Schemas{
						"inlineBare": val(&openapi3.Schema{
							Type:        &openapi3.Types{"string"},
							Description: "Original description",
						}),
						"inlineWithReason": val(&openapi3.Schema{
							Type:        &openapi3.Types{"string"},
							Description: "Original description",
						}),
						"refBare":       ref("OtherSchema"),
						"refWithReason": ref("OtherSchema"),
						"notDeprecated": val(&openapi3.Schema{
							Type:        &openapi3.Types{"string"},
							Description: "Active field",
						}),
					},
				}),
			},
		},
	}

	docs := map[string]string{
		"Widget.inlineBare":       "Original description",
		"Widget.inlineWithReason": "Original description",
		"Widget.refBare":          "Doc comment for refBare",
		"Widget.refWithReason":    "Doc comment for refWithReason",
	}

	deprecations := []fieldDeprecation{
		{path: fieldPath{schema: "Widget", steps: []fieldPathStep{{kind: pathProp, name: "inlineBare"}}}, reason: ""},
		{path: fieldPath{schema: "Widget", steps: []fieldPathStep{{kind: pathProp, name: "inlineWithReason"}}}, reason: "use newField instead"},
		{path: fieldPath{schema: "Widget", steps: []fieldPathStep{{kind: pathProp, name: "refBare"}}}, reason: ""},
		{path: fieldPath{schema: "Widget", steps: []fieldPathStep{{kind: pathProp, name: "refWithReason"}}}, reason: "use otherRef instead"},
	}

	if err := restoreRefDescriptionsTyped(doc, docs, deprecations); err != nil {
		t.Fatalf("restoreRefDescriptionsTyped failed: %v", err)
	}

	widgetProps := doc.Components.Schemas["Widget"].Value.Properties

	// 1. Inline bare deprecation
	inlineBare := widgetProps["inlineBare"]
	if !inlineBare.Value.Deprecated {
		t.Errorf("inlineBare.Deprecated = false, want true")
	}
	if inlineBare.Value.Description != "Original description" {
		t.Errorf("inlineBare.Description = %q, want %q", inlineBare.Value.Description, "Original description")
	}

	// 2. Inline deprecation with reason
	inlineReason := widgetProps["inlineWithReason"]
	if !inlineReason.Value.Deprecated {
		t.Errorf("inlineWithReason.Deprecated = false, want true")
	}
	wantInlineDesc := "Original description\n\nDeprecated: use newField instead"
	if inlineReason.Value.Description != wantInlineDesc {
		t.Errorf("inlineWithReason.Description = %q, want %q", inlineReason.Value.Description, wantInlineDesc)
	}

	// 3. Wrapped $ref bare deprecation
	refBare := widgetProps["refBare"]
	if !refBare.Value.Deprecated {
		t.Errorf("refBare.Deprecated = false, want true")
	}
	if refBare.Value.Description != "Doc comment for refBare" {
		t.Errorf("refBare.Description = %q, want %q", refBare.Value.Description, "Doc comment for refBare")
	}
	if len(refBare.Value.AllOf) != 1 || refBare.Value.AllOf[0].Ref != refPrefix+"OtherSchema" {
		t.Errorf("refBare.AllOf = %v, want allOf with ref OtherSchema", refBare.Value.AllOf)
	}

	// 4. Wrapped $ref deprecation with reason
	refReason := widgetProps["refWithReason"]
	if !refReason.Value.Deprecated {
		t.Errorf("refWithReason.Deprecated = false, want true")
	}
	wantRefDesc := "Doc comment for refWithReason\n\nDeprecated: use otherRef instead"
	if refReason.Value.Description != wantRefDesc {
		t.Errorf("refWithReason.Description = %q, want %q", refReason.Value.Description, wantRefDesc)
	}
	if len(refReason.Value.AllOf) != 1 || refReason.Value.AllOf[0].Ref != refPrefix+"OtherSchema" {
		t.Errorf("refWithReason.AllOf = %v, want allOf with ref OtherSchema", refReason.Value.AllOf)
	}

	// 5. Not deprecated field
	notDep := widgetProps["notDeprecated"]
	if notDep.Value.Deprecated {
		t.Errorf("notDeprecated.Deprecated = true, want false")
	}
	if notDep.Value.Description != "Active field" {
		t.Errorf("notDeprecated.Description = %q, want %q", notDep.Value.Description, "Active field")
	}
}

func TestNestedInlineDefault(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#A: {
	nested: {
		enabled: *false | bool @gemara(default=false)
	}
}
`
	ctx := cuecontext.New()
	v := ctx.CompileString(src)
	if err := v.Err(); err != nil {
		t.Fatalf("compile CUE: %v", err)
	}
	defA := v.LookupPath(cue.ParsePath("#A"))
	emptyNested := map[string]any{"nested": map[string]any{}}
	unified := defA.Unify(ctx.Encode(emptyNested))
	if err := unified.Validate(cue.Concrete(true)); err != nil {
		t.Fatalf("raw CUE rejected %v: %v", emptyNested, err)
	}
	gotCUEDefault, err := unified.LookupPath(cue.ParsePath("nested.enabled")).Bool()
	if err != nil || gotCUEDefault != false {
		t.Fatalf("CUE default for nested.enabled = %v (err=%v), want false", gotCUEDefault, err)
	}

	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	schemaA := loaded.Components.Schemas["A"].Value
	nested := schemaA.Properties["nested"].Value
	enabled := nested.Properties["enabled"].Value
	if enabled.Default != false {
		t.Errorf("A.nested.enabled.Default = %#v, want false", enabled.Default)
	}
	if slicesContainString(nested.Required, "enabled") {
		t.Errorf("A.nested.required still contains %q: %v", "enabled", nested.Required)
	}
	for _, tc := range []struct {
		name  string
		value map[string]any
		valid bool
	}{
		{"omitted defaulted field", map[string]any{"nested": map[string]any{}}, true},
		{"explicit false", map[string]any{"nested": map[string]any{"enabled": false}}, true},
		{"explicit true", map[string]any{"nested": map[string]any{"enabled": true}}, true},
		{"invalid string", map[string]any{"nested": map[string]any{"enabled": "yes"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := schemaA.VisitJSON(tc.value)
			if (err == nil) != tc.valid {
				t.Errorf("VisitJSON(%v) err = %v, want valid=%v", tc.value, err, tc.valid)
			}
		})
	}
}

func TestNestedDefaultsMultiLevelAndTopLevelTypes(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#A: {
	flag:  *false | bool @gemara(default=false)
	count: *42 | int     @gemara(default=42)
	mode:  *"auto" | string @gemara(default="auto")
	level1: {
		siblingReq: string
		level2: {
			req:  string
			leaf: *false | bool @gemara(default=false)
		}
	}
}
`
	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	schemaA := loaded.Components.Schemas["A"].Value

	if got := schemaA.Properties["flag"].Value.Default; got != false {
		t.Errorf("A.flag.Default = %#v, want false", got)
	}
	if got := schemaA.Properties["count"].Value.Default; got != float64(42) {
		t.Errorf("A.count.Default = %#v, want 42", got)
	}
	if got := schemaA.Properties["mode"].Value.Default; got != "auto" {
		t.Errorf("A.mode.Default = %#v, want auto", got)
	}
	level2 := schemaA.Properties["level1"].Value.Properties["level2"].Value
	if got := level2.Properties["leaf"].Value.Default; got != false {
		t.Errorf("A.level1.level2.leaf.Default = %#v, want false", got)
	}
	if slicesContainString(level2.Required, "leaf") {
		t.Errorf("level2.Required still contains leaf: %v", level2.Required)
	}
	if !slicesContainString(level2.Required, "req") {
		t.Errorf("level2.Required lost unrelated required field req: %v", level2.Required)
	}

	for _, tc := range []struct {
		name  string
		value map[string]any
		valid bool
	}{
		{
			"all defaulted omitted",
			map[string]any{"level1": map[string]any{"siblingReq": "s", "level2": map[string]any{"req": "r"}}},
			true,
		},
		{
			"missing outer siblingReq",
			map[string]any{"level1": map[string]any{"level2": map[string]any{"req": "r"}}},
			false,
		},
		{
			"missing inner req",
			map[string]any{"level1": map[string]any{"siblingReq": "s", "level2": map[string]any{}}},
			false,
		},
		{
			"missing level2",
			map[string]any{"level1": map[string]any{"siblingReq": "s"}},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := schemaA.VisitJSON(tc.value)
			if (err == nil) != tc.valid {
				t.Errorf("VisitJSON(%v) err = %v, want valid=%v", tc.value, err, tc.valid)
			}
		})
	}
}

func TestNestedDefaultsLiteralPropertyNamesAndRepeatedUse(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#A: {
	"feature.flags": *false | bool @gemara(default=false)
	"a-b.c":         *"x" | string @gemara(default="x")
	feature: {
		flags: *true | bool @gemara(default=true)
	}
	first: {
		mode: *"fast" | string @gemara(default="fast")
	}
	second: {
		mode: *"safe" | string @gemara(default="safe")
	}
}
`
	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	schemaA := loaded.Components.Schemas["A"].Value

	if got := schemaA.Properties["feature.flags"].Value.Default; got != false {
		t.Errorf(`A["feature.flags"].Default = %#v, want false`, got)
	}
	if got := schemaA.Properties["a-b.c"].Value.Default; got != "x" {
		t.Errorf(`A["a-b.c"].Default = %#v, want "x"`, got)
	}
	if got := schemaA.Properties["feature"].Value.Properties["flags"].Value.Default; got != true {
		t.Errorf("A.feature.flags.Default = %#v, want true", got)
	}
	if got := schemaA.Properties["first"].Value.Properties["mode"].Value.Default; got != "fast" {
		t.Errorf("A.first.mode.Default = %#v, want fast", got)
	}
	if got := schemaA.Properties["second"].Value.Properties["mode"].Value.Default; got != "safe" {
		t.Errorf("A.second.mode.Default = %#v, want safe", got)
	}
	if err := schemaA.VisitJSON(map[string]any{
		"feature": map[string]any{},
		"first":   map[string]any{},
		"second":  map[string]any{},
	}); err != nil {
		t.Errorf("VisitJSON with all defaulted properties omitted failed: %v", err)
	}
}

func TestNestedInvalidDefaultDirectives(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantSub string
	}{
		{
			name: "mismatched nested default",
			src: `@gemara(status="stable")
package p
#A: { nested: { enabled: *false | bool @gemara(default=true) } }
`,
			wantSub: "#A.nested.enabled",
		},
		{
			name: "missing CUE default",
			src: `@gemara(status="stable")
package p
#A: { nested: { enabled: bool @gemara(default=false) } }
`,
			wantSub: "#A.nested.enabled",
		},
		{
			name: "malformed directive argument",
			src: `@gemara(status="stable")
package p
#A: { nested: { enabled: *false | bool @gemara(bogus=1) } }
`,
			wantSub: "#A.nested.enabled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := convertSource(t, tt.src)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error %q does not identify %q", err.Error(), tt.wantSub)
			}
		})
	}
}

func TestNestedDefaultsSharedReferences(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#Flag: bool
#Shared: {
	enabled: bool
	other:   string
}
#A: {
	f: *false | #Flag @gemara(default=false)
	x: #Shared & {
		enabled: *false | bool @gemara(default=false)
	}
}
#B: {
	f: #Flag
	y: #Shared
}
`
	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	schemaA := loaded.Components.Schemas["A"].Value
	schemaB := loaded.Components.Schemas["B"].Value

	if err := schemaA.VisitJSON(map[string]any{"x": map[string]any{"other": "ok"}}); err != nil {
		t.Errorf("A rejected omitted defaulted fields: %v", err)
	}
	if err := schemaA.VisitJSON(map[string]any{"x": map[string]any{}}); err == nil {
		t.Error("A accepted missing required field x.other")
	}
	if err := schemaB.VisitJSON(map[string]any{"y": map[string]any{"other": "ok"}}); err == nil {
		t.Error("B accepted missing required field f and y.enabled (shared component was mutated)")
	}
	if err := schemaB.VisitJSON(map[string]any{"f": true, "y": map[string]any{"other": "ok"}}); err == nil {
		t.Error("B accepted missing required field y.enabled (shared #Shared was mutated)")
	}
	if err := schemaB.VisitJSON(map[string]any{"f": true, "y": map[string]any{"enabled": true, "other": "ok"}}); err != nil {
		t.Errorf("B rejected valid complete object: %v", err)
	}
}

func TestNestedDefaultsListAndDictionaryInlineObjects(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#A: {
	items: [...{
		enabled: *false | bool @gemara(default=false)
		name:    string
	}]
	entries: {[string]: {
		enabled: *false | bool @gemara(default=false)
		name:    string
	}}
}
`
	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	schemaA := loaded.Components.Schemas["A"].Value

	for _, tc := range []struct {
		name  string
		value map[string]any
		valid bool
	}{
		{
			"empty list and defaulted dict entry",
			map[string]any{"items": []any{}, "entries": map[string]any{"k": map[string]any{"name": "a"}}},
			true,
		},
		{
			"defaulted list item",
			map[string]any{"items": []any{map[string]any{"name": "a"}}, "entries": map[string]any{}},
			true,
		},
		{
			"list item missing required name",
			map[string]any{"items": []any{map[string]any{}}, "entries": map[string]any{}},
			false,
		},
		{
			"list item invalid enabled type",
			map[string]any{"items": []any{map[string]any{"name": "a", "enabled": "bad"}}, "entries": map[string]any{}},
			false,
		},
		{
			"dict entry missing required name",
			map[string]any{"items": []any{}, "entries": map[string]any{"k": map[string]any{}}},
			false,
		},
		{
			"dict entry invalid enabled type",
			map[string]any{"items": []any{}, "entries": map[string]any{"k": map[string]any{"name": "a", "enabled": "bad"}}},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := schemaA.VisitJSON(tc.value)
			if (err == nil) != tc.valid {
				t.Errorf("VisitJSON(%v) err = %v, want valid=%v", tc.value, err, tc.valid)
			}
		})
	}
}

func TestNestedDeprecationAndSharedRefIsolation(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#Shared: {
	f?: string
}
#A: {
	nested: {
		// Existing doc
		old?: string @deprecated("use new instead")
	}
	x: #Shared & {
		f?: string @deprecated("use g")
	}
}
#B: {
	y: #Shared
}
`
	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	oldProp := loaded.Components.Schemas["A"].Value.Properties["nested"].Value.Properties["old"].Value
	if !oldProp.Deprecated {
		t.Error("A.nested.old.Deprecated = false, want true")
	}
	wantDesc := "Existing doc\n\nDeprecated: use new instead"
	if oldProp.Description != wantDesc {
		t.Errorf("A.nested.old.Description = %q, want %q", oldProp.Description, wantDesc)
	}
	if strings.Count(oldProp.Description, "Deprecated:") != 1 {
		t.Errorf("A.nested.old.Description duplicated deprecation: %q", oldProp.Description)
	}
	if loaded.Components.Schemas["Shared"].Value.Properties["f"].Value.Deprecated {
		t.Error("Shared.f was mutated to Deprecated = true")
	}
}

func TestNestedDefaultsRecursiveAndSiblings(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#Sub: {
	tag:   string
	flag?: bool
}
#Node: {
	name:    string
	enabled: *false | bool @gemara(default=false)
	next?: #Node & {
		enabled: *false | bool @gemara(default=false)
	}
	children?: [...#Node]
	left?: #Sub & {
		flag: *true | bool @gemara(default=true)
	}
	right?: #Sub & {
		flag: *false | bool @gemara(default=false)
	}
}
`
	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	node := loaded.Components.Schemas["Node"].Value
	if err := node.VisitJSON(map[string]any{"name": "root", "left": map[string]any{"tag": "a"}, "right": map[string]any{"tag": "b"}}); err != nil {
		t.Errorf("Node rejected omitted defaulted fields on left/right: %v", err)
	}
	if err := node.VisitJSON(map[string]any{"name": "root", "left": map[string]any{}}); err == nil {
		t.Error("Node accepted missing required tag on left")
	}
}

func TestNestedDefaultDoesNotBlockHelperRuleOnParent(t *testing.T) {
	const src = `@gemara(status="stable")
package p

#T: {id: string}
#B: {
	k: string
	f?: #T
	nested: {
		enabled: *false | bool @gemara(default=false)
	}
}
#_BStrict: {@go(-)} & #B & {
	k: string
	if k != "x" {f: #T}
}
#Doc: {
	b: #_BStrict
}
`
	doc, err := convertSource(t, src)
	if err != nil {
		t.Fatalf("convertSource failed: %v", err)
	}
	loaded := reloaded(t, doc)
	schemaB := loaded.Components.Schemas["B"].Value
	if err := schemaB.VisitJSON(map[string]any{"k": "y", "nested": map[string]any{}}); err == nil {
		t.Error("expected helper rule on #B to reject k=y without f")
	}
	if err := schemaB.VisitJSON(map[string]any{"k": "y", "f": map[string]any{"id": "1"}, "nested": map[string]any{}}); err != nil {
		t.Errorf("expected #B with nested default omitted to validate: %v", err)
	}
}
