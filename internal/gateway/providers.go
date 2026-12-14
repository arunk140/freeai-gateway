package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"freeai-gateway/internal/config"
)

const (
	providerAPIsFreeLLM = "apisfreellm"
	providerAIHorde     = "aihorde"
	providerHFSpace     = "hfspaces"
	providerOVH         = "ovh"
	providerVLMRun      = "vlmrun"
	providerKilo        = "kilo"
	providerBlockRun    = "blockrun"
	providerUncensored  = "uncensored-llm"
	providerOllama      = "ollama"
	providerLMStudio    = "lmstudio"
)

func providerTimeouts() map[string]time.Duration {
	return map[string]time.Duration{
		providerAPIsFreeLLM: 45 * time.Second,
		providerAIHorde:     75 * time.Second,
		providerHFSpace:     120 * time.Second,
		providerOVH:         45 * time.Second,
		providerVLMRun:      30 * time.Second,
		providerKilo:        45 * time.Second,
		providerBlockRun:    45 * time.Second,
		providerUncensored:  20 * time.Second,
		providerOllama:      120 * time.Second,
		providerLMStudio:    120 * time.Second,
	}
}

func timeoutFor(cfg config.Config, id string) time.Duration {
	if cfg.AttemptTimeout > 0 {
		return cfg.AttemptTimeout
	}
	if d, ok := providerTimeouts()[id]; ok {
		return d
	}
	return 60 * time.Second
}

var ovhChatModels = []string{
	"gpt-oss-120b",
	"gpt-oss-20b",
	"Qwen2.5-VL-72B-Instruct",
	"Mistral-Small-3.2-24B-Instruct-2506",
	"Meta-Llama-3_3-70B-Instruct",
	"Qwen3.5-9B",
	"Qwen3.5-397B-A17B",
	"Qwen3.6-27B",
	"Qwen3.8-27B",
	"DeepSeek-V4.1-Flash-1017",
	"qwen3.6-35b-a3b",
	"gemma-4-26b-a4b",
	"qwen3-vl-30b-a3b",
	"nemotron3-nano-30b",
	"nemotron3-omni-30b",
	"laguna-xs-2.1",
	"solaria-3",
}

var blockRunFreeModels = []string{
	"nvidia/nemotron-3-super-120b",
	"nvidia/nemotron-3-nano-omni-30b-a3b-reasoning",
	"nvidia/nemotron-3.5-lightning",
	"nvidia/nemotron-3-ultra-550b",
	"poolside/laguna-xs-2.1",
	"nvidia/nemotron-3.5-bolt",
	"nvidia/minimax-m3.1-flash",
	"stepfun/step-5-preview",
	"thinkingmachines/inkling-2-small",
}

var kiloFreeModels = []string{
	"nvidia/nemotron-3.5-lightning:free",
	"nvidia/nemotron-3-ultra-550b-a55b:free",
	"nvidia/nemotron-3.5-super-vl:free",
	"nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free",
	"meta/muse-ember-1.1:free",
	"upstage/solar-mini-4-5-free",
	"z-ai/glm-5.3:free",
	"kilo-auto/free",
}

var hordeStaticModels = []string{
	"koboldcpp/Qwen3.5-35B-A3B-heretic-v2",
	"koboldcpp/Cydonia-24B-v4.3-heretic-v2.Q4_K_M",
	"koboldcpp/gemma-4-31B-it-heretic",
	"koboldcpp/gemma-4-26B-A4B-it-uncensored-heretic",
	"koboldcpp/G4-MeroMero-26B-A4B-it-uncensored-heretic",
	"koboldcpp/L3-8B-Stheno-v3.2",
	"koboldcpp/L3-8B-Lunaris-v1.i1-Q4_K_M",
}

func defaultGradioSpaces() []gradioSpaceSpec {
	return []gradioSpaceSpec{
		{
			// Verified keyless on 2026-12-14. CPU Space, Gradio /respond API.
			// Returns ["reply", null].
			Slug: "Jamesb040/Uncensored-Text-Hermes-3-Llama-3.2-3B",
			API:  "/respond",
			Args: []gradioArgSpec{
				{Kind: gradioArgMessage, Type: "string"},
				{Kind: gradioArgSystem, Type: "string", Default: "You are a helpful assistant."},
				{Kind: gradioArgTemperature, Type: "number", Default: 0.7, MinFloat: 0, MaxFloat: 2},
				{Kind: gradioArgMaxTokens, Type: "int", Default: 1024, MinInt: 128, MaxInt: 4096},
				{Kind: gradioArgTopP, Type: "number", Default: 0.95, MinFloat: 0, MaxFloat: 1},
			},
		},
	}
}

func buildProviders(cfg config.Config, client *http.Client) ([]Provider, error) {
	known := []string{
		providerAPIsFreeLLM, providerAIHorde, providerHFSpace, providerOVH,
		providerVLMRun, providerKilo, providerBlockRun, providerUncensored,
		providerOllama, providerLMStudio,
	}
	seen := map[string]bool{}
	var providers []Provider

	for _, id := range cfg.Providers {
		if seen[id] {
			continue
		}
		seen[id] = true
		timeout := timeoutFor(cfg, id)

		switch id {
		case providerAPIsFreeLLM:
			static := modelsFromIDs(id, "free-ai")
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      "https://api.apillmfree.com/v1",
				apiKey:       "none",
				defaultModel: "free-ai",
				staticModels: static,
				timeout:      timeout,
			}, client))

		case providerAIHorde:
			static := modelsFromIDs(id, hordeStaticModels...)
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:               id,
				baseURL:          "https://oai.aihorde.net/v1",
				apiKey:           cfg.AIHordeKey,
				defaultModel:     hordeStaticModels[0],
				staticModels:     static,
				timeout:          timeout,
				parseModels:      parseHordeModels,
				selectCandidates: hordeCandidates,
			}, client))

		case providerHFSpace:
			providers = append(providers, newGradioProvider(id, timeout, defaultGradioSpaces(), client))

		case providerOVH:
			allow := make(map[string]bool, len(ovhChatModels))
			for _, model := range ovhChatModels {
				allow[model] = true
			}
			static := modelsFromIDs(id, ovhChatModels...)
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1",
				defaultModel: "gpt-oss-20b",
				staticModels: static,
				timeout:      timeout,
				parseModels:  allowlistParser(allow),
			}, client))

		case providerVLMRun:
			static := modelsFromIDs(id, "qwen/qwen3.5-0.8b")
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      "https://gateway.vlm.run/v1/openai",
				defaultModel: "qwen/qwen3.5-0.8b",
				staticModels: static,
				timeout:      timeout,
				parseModels:  staticParser(static),
			}, client))

		case providerKilo:
			static := modelsFromIDs(id, kiloFreeModels...)
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      "https://ai-gateway.kilo.ai/api/v1",
				defaultModel: "nvidia/nemotron-3.5-lightning:free",
				staticModels: static,
				timeout:      timeout,
				parseModels:  parseKiloModels,
			}, client))

		case providerBlockRun:
			static := modelsFromIDs(id, blockRunFreeModels...)
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      "https://blockrun.ai/api/v1",
				defaultModel: "nvidia/nemotron-3.5-lightning",
				staticModels: static,
				timeout:      timeout,
				parseModels:  parseBlockRunModels,
			}, client))

		case providerUncensored:
			static := modelsFromIDs(id, "uncensored-llm-70b", "uncensored-llm-70b-32b", "uncensored-llm-70b-8b")
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      "https://uncensored-llm.sbs/v1",
				apiKey:       "none",
				defaultModel: "uncensored-llm-70b",
				staticModels: static,
				timeout:      timeout,
				parseModels:  prefixParser("uncensored-llm-"),
			}, client))

		case providerOllama:
			var static []ModelInfo
			if cfg.OllamaModel != "" {
				static = modelsFromIDs(id, cfg.OllamaModel)
			}
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      cfg.OllamaBaseURL,
				defaultModel: cfg.OllamaModel,
				staticModels: static,
				timeout:      timeout,
			}, client))

		case providerLMStudio:
			var static []ModelInfo
			if cfg.LMStudioModel != "" {
				static = modelsFromIDs(id, cfg.LMStudioModel)
			}
			providers = append(providers, newOpenAIProvider(openAIProviderConfig{
				id:           id,
				baseURL:      cfg.LMStudioBaseURL,
				defaultModel: cfg.LMStudioModel,
				staticModels: static,
				timeout:      timeout,
			}, client))

		default:
			return nil, fmt.Errorf("unknown provider %q; valid providers: %s", id, strings.Join(known, ", "))
		}
	}
	return providers, nil
}
