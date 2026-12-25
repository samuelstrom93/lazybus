package bus

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Property tests for Pending Edits: random edit sequences against a plain
// map from property key to the value the copy must carry.

func drawValue(t *rapid.T, typ PropertyType) any {
	switch typ {
	case TypeInt:
		return rapid.Int32().Draw(t, "int")
	case TypeLong:
		return rapid.Int64().Draw(t, "long")
	case TypeDouble:
		return rapid.Float64().Draw(t, "double")
	case TypeBool:
		return rapid.Bool().Draw(t, "bool")
	case TypeGUID:
		return rapid.StringMatching(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`).Draw(t, "guid")
	case TypeDateTime:
		zone := time.FixedZone("", 60*rapid.IntRange(-12*60, 14*60).Draw(t, "zone minutes"))
		return time.Unix(rapid.Int64Range(0, 4e9).Draw(t, "seconds"), rapid.Int64Range(0, 999_999_999).Draw(t, "nanoseconds")).In(zone)
	}
	return rapid.String().Draw(t, "string")
}

func drawTyped(t *rapid.T) (PropertyType, any) {
	typ := rapid.SampledFrom(PropertyTypes()).Draw(t, "type")
	return typ, drawValue(t, typ)
}

func sameProperty(a, b Property) bool {
	return a.Key == b.Key && a.Type == b.Type && SameValue(a.Value, b.Value)
}

func TestPropertyEditsMatchAMap(t *testing.T) {
	keys := []string{"a", "b", "c", "d", "e"}
	rapid.Check(t, func(t *rapid.T) {
		var orig []Property
		for _, k := range rapid.SliceOfDistinct(rapid.SampledFrom(keys), rapid.ID[string]).Draw(t, "original keys") {
			typ, v := drawTyped(t)
			orig = append(orig, Property{Key: k, Type: typ, Value: v})
		}
		model := map[string]Property{}
		for _, p := range orig {
			model[p.Key] = p
		}
		var e Edits
		key := rapid.SampledFrom(append(Markers(), keys...))

		// step applies one edit and checks that the Edits it started from
		// did not change.
		step := func(edit func(Edits) (Edits, error)) error {
			before := slices.Clone(e.Properties)
			next, err := edit(e)
			if !reflect.DeepEqual(before, slices.Clone(e.Properties)) {
				t.Fatalf("the receiver changed: %+v → %+v", before, e.Properties)
			}
			e = next
			return err
		}
		set := func(k string, p Property) {
			err := step(func(e Edits) (Edits, error) {
				return e.SetProperty(orig, PropertyEdit{Key: k, Type: p.Type, Value: p.Value})
			})
			if (err != nil) != IsMarker(k) {
				t.Fatalf("set %s: %v", k, err)
			}
			if err == nil {
				model[k] = Property{Key: k, Type: p.Type, Value: p.Value}
			}
		}
		t.Repeat(map[string]func(*rapid.T){
			"set": func(t *rapid.T) {
				typ, v := drawTyped(t)
				set(key.Draw(t, "key"), Property{Type: typ, Value: v})
			},
			"set back": func(t *rapid.T) {
				if len(orig) == 0 {
					t.Skip("no original properties")
				}
				p := rapid.SampledFrom(orig).Draw(t, "original")
				set(p.Key, p)
			},
			"toggle remove": func(t *rapid.T) {
				k := key.Draw(t, "key")
				o, hadIt := findProperty(orig, k)
				_, has := model[k]
				err := step(func(e Edits) (Edits, error) { return e.ToggleRemove(orig, k) })
				if (err != nil) != (IsMarker(k) || !hadIt && !has) {
					t.Fatalf("toggle remove %s: %v", k, err)
				}
				switch {
				case err != nil:
				case has:
					delete(model, k)
				default:
					model[k] = o
				}
			},
			"": func(t *rapid.T) { checkEdits(t, e, orig, model) },
		})
	})
}

// checkEdits: the copy carries exactly the model's properties, the kept
// ones in their original order, and there is one edit per difference.
func checkEdits(t *rapid.T, e Edits, orig []Property, model map[string]Property) {
	if err := e.Validate(); err != nil {
		t.Fatalf("edits made through the API are invalid: %v", err)
	}
	marker := Property{Key: MarkerDeadLetterReason, Type: TypeString, Value: "r"}
	got := e.ApplyProperties(append([]Property{marker}, orig...))
	byKey := map[string]Property{}
	for _, p := range got {
		byKey[p.Key] = p
	}
	if len(byKey) != len(got) || !maps.EqualFunc(byKey, model, sameProperty) {
		t.Fatalf("copy has %+v, want %+v", got, model)
	}
	var kept, wantKept []string
	changes := 0
	for _, p := range orig {
		m, ok := model[p.Key]
		if ok {
			wantKept = append(wantKept, p.Key)
		}
		if !ok || !sameProperty(m, p) {
			changes++
		}
	}
	for _, p := range got[:min(len(wantKept), len(got))] {
		kept = append(kept, p.Key)
	}
	if !slices.Equal(kept, wantKept) {
		t.Fatalf("kept properties in order %v, want %v first", kept, wantKept)
	}
	changes += len(got) - len(wantKept) // the added ones
	if e.Count() != changes || e.IsZero() != (changes == 0) {
		t.Fatalf("Count = %d, IsZero = %v for %d changes: %+v", e.Count(), e.IsZero(), changes, e.Properties)
	}
}

func TestPropertyParseValueRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		typ, v := drawTyped(t)
		text, _ := v.(string)
		switch v := v.(type) {
		case int32:
			text = strconv.FormatInt(int64(v), 10)
		case int64:
			text = strconv.FormatInt(v, 10)
		case float64:
			text = strconv.FormatFloat(v, 'g', -1, 64)
		case bool:
			text = strconv.FormatBool(v)
		case time.Time:
			text = v.Format(time.RFC3339Nano)
		}
		got, err := ParseValue(typ, text)
		if err != nil || !SameValue(got, v) {
			t.Fatalf("ParseValue(%v, %q) = %v (%v), want %v", typ, text, got, err, v)
		}
	})
}

// Whatever text ParseValue accepts makes a valid edit.
func TestPropertyParsedValuesAreValidEdits(t *testing.T) {
	text := rapid.OneOf(
		rapid.String(),
		rapid.StringMatching(`[ ]?[-+]?[0-9]{1,20}(\.[0-9]{1,3})?(e[-+]?[0-9]{1,3})?[ ]?`),
		rapid.StringMatching(`(urn:uuid:|\{)?[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}\}?`),
		rapid.SampledFrom([]string{"NaN", "Inf", "-inf", "TRUE", "true", " false ", "null", "2026-09-18T22:15:00+02:00"}),
	)
	rapid.Check(t, func(t *rapid.T) {
		typ, s := rapid.SampledFrom(PropertyTypes()).Draw(t, "type"), text.Draw(t, "text")
		v, err := ParseValue(typ, s)
		if err != nil {
			return
		}
		if err := (Edits{Properties: []PropertyEdit{{Key: "k", Type: typ, Value: v}}}).Validate(); err != nil {
			t.Fatalf("ParseValue(%v, %q) = %#v is refused: %v", typ, s, v, err)
		}
		if !SameValue(v, v) {
			t.Fatalf("ParseValue(%v, %q) = %#v is not equal to itself", typ, s, v)
		}
	})
}
