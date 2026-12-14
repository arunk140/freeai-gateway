package gateway

import "testing"

func TestParseHordeModels(t *testing.T) {
	data := []byte(`{"data":[
		{"id":"koboldcpp/heretic-model","created":123,"x_horde":{"workers":3,"queued":7.5}},
		{"id":"koboldcpp/plain","created":100}
	]}`)
	models, err := parseHordeModels(data, "aihorde")
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("len = %d", len(models))
	}
	if models[0].Workers != 3 || models[0].Queued != 7.5 {
		t.Fatalf("horde metadata = %#v", models[0])
	}
	if models[0].OwnedBy != "aihorde" || models[0].Object != "model" {
		t.Fatalf("model = %#v", models[0])
	}
}

func TestParseKiloModelsFiltersFree(t *testing.T) {
	data := []byte(`{"data":[
		{"id":"free/model:free","isFree":true},
		{"id":"paid/model","isFree":false},
		{"id":"kilo-auto/free","isFree":true},
		{"id":"suffix/free-model:free"}
	]}`)
	models, err := parseKiloModels(data, "kilo")
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	ids := map[string]bool{}
	for _, m := range models {
		ids[m.ID] = true
	}
	for _, want := range []string{"free/model:free", "kilo-auto/free", "suffix/free-model:free"} {
		if !ids[want] {
			t.Fatalf("missing %s in %#v", want, ids)
		}
	}
	if ids["paid/model"] {
		t.Fatalf("paid model included: %#v", ids)
	}
}

func TestParseBlockRunModelsFiltersFree(t *testing.T) {
	data := []byte(`{"data":[
		{"id":"free-model","billing_mode":"free","pricing":{"input":0,"output":0}},
		{"id":"zero-price","pricing":{"input":0,"output":0}},
		{"id":"paid-model","billing_mode":"paid","pricing":{"input":8,"output":40}},
		{"id":"no-pricing-paid","billing_mode":"paid","pricing":{"input":1,"output":2}}
	]}`)
	models, err := parseBlockRunModels(data, "blockrun")
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if len(models) != 2 || models[0].ID != "free-model" || models[1].ID != "zero-price" {
		t.Fatalf("models = %#v", models)
	}
}

func TestParseGenericModelsRejectsInvalid(t *testing.T) {
	if _, err := parseGenericModels([]byte(`not json`), "x"); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestAllowlistParser(t *testing.T) {
	data := []byte(`{"data":[
		{"id":"gpt-oss-20b"},
		{"id":"whisper-large-v3-turbo"},
		{"id":"Qwen3.5-9B"}
	]}`)
	allow := map[string]bool{"gpt-oss-20b": true, "Qwen3.5-9B": true}
	models, err := allowlistParser(allow)(data, "ovh")
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("models = %#v", models)
	}
}

func TestDeriveSpaceSubdomain(t *testing.T) {
	cases := map[string]string{
		"Jamesb040/Uncensored-Text-Hermes-3-Llama-3.2-3B": "jamesb040-uncensored-text-hermes-3-llama-3-2-3b",
		"Owner/Space_Name": "owner-space-name",
	}
	for in, want := range cases {
		if got := deriveSpaceSubdomain(in); got != want {
			t.Fatalf("deriveSpaceSubdomain(%q) = %q, want %q", in, got, want)
		}
	}
}
