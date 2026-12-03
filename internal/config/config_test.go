package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// clearEnv neutralizes every environment variable Load reads by setting it to
// the empty string, so a test starts from Load's built-in defaults regardless
// of the ambient environment. Every accessor (getOr/atoiOr/atofOr/isTruthy and
// direct os.Getenv) treats "" identically to unset, so this reliably simulates
// an unset variable. t.Setenv restores the prior value when the (sub)test ends.
func clearEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"DATA_DIR", "BACKEND_PORT", "LLM_PROVIDER",
		"OLLAMA_URL", "OLLAMA_MODEL", "OLLAMA_TIMEOUT",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_CHAT_MODEL",
		"OPENAI_TIMEOUT", "OPENAI_API_MODE", "OPENAI_REASONING_EFFORT", "OPENAI_TEMPERATURE",
		"AGENT_VECTOR_COLLECTION", "AGENT_DEDUP_DISTANCE",
		"OLLAMA_EMBED_MODEL", "OPENAI_EMBED_MODEL",
		"DIGITALOCEAN_API_KEY", "DIGITALOCEAN_BASE_URL",
		"DIGITALOCEAN_CHAT_MODEL", "DIGITALOCEAN_EMBED_MODEL",
		"DIGITALOCEAN_TIMEOUT",
		"OPENCODE_API_KEY", "OPENCODE_GO_API_KEY", "OPENCODE_ZEN_API_KEY",
		"OPENCODE_BASE_URL", "OPENCODE_CHAT_MODEL", "OPENCODE_SESSION_ID",
		"OPENCODE_TIMEOUT", "EMBED_PROVIDER",
		"OPENCODE_LIMIT_5H", "OPENCODE_LIMIT_WEEKLY", "OPENCODE_LIMIT_MONTHLY",
		"FALLBACK_PROVIDER", "FALLBACK_CHAT_MODEL", "FALLBACK_COOLDOWN_SEC", "CHAT_MODEL",
		"BACKGROUND_PROVIDER", "BACKGROUND_CHAT_MODEL", "ALERT_TELEGRAM_CHAT", "ALERT_QUOTA_THRESHOLDS",
		"ALERT_FALLBACK", "SCHEDULER_QUOTA_GUARD_PCT", "SCHEDULER_QUOTA_GUARD_ACTION",
		"STT_BASE_URL", "STT_API_KEY", "STT_MODEL", "STT_TIMEOUT", "NOTIFY_TELEGRAM_DEFAULT_CHAT",
		"SKILL_HTTP_TIMEOUT", "SKILL_SHELL_ENABLED", "SKILL_SSH_ENABLED",
		"SKILL_SSH_PRIVATE_KEY", "SKILL_SSH_DEFAULT_USER", "SKILL_SSH_IDENTITY_FILE",
		"SKILL_ALLOW_PRIVATE_NETWORKS", "SKILL_SHELL_SANDBOX", "SKILL_SHELL_SANDBOX_NETWORK",
		"SKILL_SHELL_SANDBOX_WRITABLE", "SKILL_SSH_KNOWN_HOSTS", "SKILL_SSH_HOST_KEY_POLICY",
		"MEMORY_DEFAULT_TTL_DAYS", "MCP_CONNECT_WAIT_SEC", "MCP_REFRESH_SEC",
		"SKILL_WORKSPACE_DIR", "SKILL_WORKSPACE_MAX_MB", "SKILL_GITHUB_TOKEN", "GITHUB_TOKEN",
		"NOTIFY_TELEGRAM_CHATS", "NOTIFY_TELEGRAM_DEFAULT_CHAT", "NOTIFY_EMAIL_TO", "NOTIFY_SMTP_HOST",
		"NOTIFY_SMTP_PORT", "NOTIFY_SMTP_USER", "NOTIFY_SMTP_PASSWORD", "NOTIFY_SMTP_FROM", "NOTIFY_WEBHOOKS",
		"AGENT_CONTEXT_TAIL", "AGENT_MEMORY_HITS", "AGENT_MAX_STEPS",
		"AGENT_PARALLEL_TOOLS", "AGENT_MAX_PARALLEL", "AGENT_TOOL_MODE",
		"AUTO_MEMORY_EXTRACT", "AUTO_MEMORY_MAX_FACTS", "AUTO_MEMORY_MIN_ANSWER_LEN",
		"PLAYGROUND_DISABLED", "SCHEDULER_TICK_SEC", "TELEGRAM_BOT_TOKEN",
		"AUDIT_MAX_BLOB_BYTES", "MCP_SERVER_DISABLED", "MCP_SERVERS",
		"AGENT_DB", "AGENT_VECTOR_DIR", "SKILLS_DIR", "SCHEDULER_DB",
		"GATEWAY_API_TOKEN", "CORS_ALLOWED_ORIGINS", "GATEWAY_ALLOWED_HOSTS",
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}
}

func TestOpenAITemperature(t *testing.T) {
	cases := []struct {
		name    string
		val     string
		wantNil bool
		want    float64
	}{
		{"empty defaults to 0.2", "", false, 0.2},
		{"explicit value", "0.7", false, 0.7},
		{"zero is honored", "0", false, 0},
		{"none omits", "none", true, 0},
		{"omit omits", "omit", true, 0},
		{"off omits (case-insensitive)", "OFF", true, 0},
		{"unparseable falls back to 0.2", "hot", false, 0.2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("OPENAI_TEMPERATURE", tc.val)
			c := Load()
			if tc.wantNil {
				if c.OpenAITemperature != nil {
					t.Fatalf("OpenAITemperature = %v, want nil (omitted)", *c.OpenAITemperature)
				}
				return
			}
			if c.OpenAITemperature == nil {
				t.Fatalf("OpenAITemperature = nil, want %v", tc.want)
			}
			if *c.OpenAITemperature != tc.want {
				t.Errorf("OpenAITemperature = %v, want %v", *c.OpenAITemperature, tc.want)
			}
		})
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	c := Load()

	if c.BackendPort != 8000 {
		t.Errorf("BackendPort = %d, want 8000", c.BackendPort)
	}
	if c.DataDir != "/app/data" {
		t.Errorf("DataDir = %q, want %q", c.DataDir, "/app/data")
	}
	if c.Provider != "ollama" {
		t.Errorf("Provider = %q, want %q", c.Provider, "ollama")
	}
	if c.OllamaURL != "http://127.0.0.1:11434" {
		t.Errorf("OllamaURL = %q, want %q", c.OllamaURL, "http://127.0.0.1:11434")
	}
	if c.OllamaModel != "llama3:latest" {
		t.Errorf("OllamaModel = %q, want %q", c.OllamaModel, "llama3:latest")
	}
	if c.OllamaTimeoutSec != 120 {
		t.Errorf("OllamaTimeoutSec = %v, want 120", c.OllamaTimeoutSec)
	}
	if c.OpenAIBaseURL != "https://api.openai.com/v1" {
		t.Errorf("OpenAIBaseURL = %q, want %q", c.OpenAIBaseURL, "https://api.openai.com/v1")
	}
	if c.OpenAITimeoutSec != 120 {
		t.Errorf("OpenAITimeoutSec = %v, want 120", c.OpenAITimeoutSec)
	}
	if c.VectorCollection != "memories" {
		t.Errorf("VectorCollection = %q, want %q", c.VectorCollection, "memories")
	}
	if c.DedupDistance != 0.08 {
		t.Errorf("DedupDistance = %v, want 0.08", c.DedupDistance)
	}
	if c.OllamaEmbedModel != "nomic-embed-text" {
		t.Errorf("OllamaEmbedModel = %q, want %q", c.OllamaEmbedModel, "nomic-embed-text")
	}
	if c.OpenAIEmbedModel != "text-embedding-3-small" {
		t.Errorf("OpenAIEmbedModel = %q, want %q", c.OpenAIEmbedModel, "text-embedding-3-small")
	}
	if c.OpenCodeBaseURL != "https://opencode.ai/zen/go/v1" {
		t.Errorf("OpenCodeBaseURL = %q, want %q", c.OpenCodeBaseURL, "https://opencode.ai/zen/go/v1")
	}
	if c.OpenCodeTimeoutSec != 120 {
		t.Errorf("OpenCodeTimeoutSec = %v, want 120", c.OpenCodeTimeoutSec)
	}
	// EmbedProvider mirrors Provider unless EMBED_PROVIDER overrides it.
	if c.EmbedProvider != "ollama" {
		t.Errorf("EmbedProvider = %q, want %q", c.EmbedProvider, "ollama")
	}
	if c.DigitalOceanBaseURL != "https://inference.do-ai.run/v1" {
		t.Errorf("DigitalOceanBaseURL = %q, want %q", c.DigitalOceanBaseURL, "https://inference.do-ai.run/v1")
	}
	if c.DigitalOceanChatModel != "meta-llama/Llama-3.3-70B-Instruct" {
		t.Errorf("DigitalOceanChatModel = %q, want %q", c.DigitalOceanChatModel, "meta-llama/Llama-3.3-70B-Instruct")
	}
	if c.DigitalOceanEmbedModel != "qwen3-embedding-0.6b" {
		t.Errorf("DigitalOceanEmbedModel = %q, want %q", c.DigitalOceanEmbedModel, "qwen3-embedding-0.6b")
	}
	if c.DigitalOceanTimeoutSec != 120 {
		t.Errorf("DigitalOceanTimeoutSec = %v, want 120", c.DigitalOceanTimeoutSec)
	}
	if c.SkillHTTPTimeout != 30 {
		t.Errorf("SkillHTTPTimeout = %v, want 30", c.SkillHTTPTimeout)
	}
	if c.SkillSSHDefaultUser != "root" {
		t.Errorf("SkillSSHDefaultUser = %q, want %q", c.SkillSSHDefaultUser, "root")
	}
	if c.ContextTail != 30 {
		t.Errorf("ContextTail = %d, want 30", c.ContextTail)
	}
	if c.MemoryHits != 5 {
		t.Errorf("MemoryHits = %d, want 5", c.MemoryHits)
	}
	if c.AgentMaxSteps != 25 {
		t.Errorf("AgentMaxSteps = %d, want 25", c.AgentMaxSteps)
	}
	if c.AgentMaxParallel != 4 {
		t.Errorf("AgentMaxParallel = %d, want 4", c.AgentMaxParallel)
	}
	if c.AutoMemoryMaxFacts != 5 {
		t.Errorf("AutoMemoryMaxFacts = %d, want 5", c.AutoMemoryMaxFacts)
	}
	if c.AutoMemoryMinAnswerLen != 80 {
		t.Errorf("AutoMemoryMinAnswerLen = %d, want 80", c.AutoMemoryMinAnswerLen)
	}
	if c.SchedulerTickSec != 60 {
		t.Errorf("SchedulerTickSec = %d, want 60", c.SchedulerTickSec)
	}
	if c.AuditMaxBlobBytes != 65536 {
		t.Errorf("AuditMaxBlobBytes = %d, want 65536", c.AuditMaxBlobBytes)
	}

	// Boolean defaults: opt-in features off, inverted toggles on.
	if c.SkillShellEnabled {
		t.Error("SkillShellEnabled = true, want false")
	}
	if c.SkillSSHEnabled {
		t.Error("SkillSSHEnabled = true, want false")
	}
	if c.AgentParallelTools {
		t.Error("AgentParallelTools = true, want false")
	}
	if c.AutoMemoryExtract {
		t.Error("AutoMemoryExtract = true, want false")
	}
	if !c.PlaygroundEnabled {
		t.Error("PlaygroundEnabled = false, want true")
	}
	if !c.MCPServerEnabled {
		t.Error("MCPServerEnabled = false, want true")
	}

	// Strings that are empty unless explicitly provided.
	if c.OpenAIAPIKey != "" {
		t.Errorf("OpenAIAPIKey = %q, want empty", c.OpenAIAPIKey)
	}
	if c.DigitalOceanAPIKey != "" {
		t.Errorf("DigitalOceanAPIKey = %q, want empty", c.DigitalOceanAPIKey)
	}
	if c.TelegramBotToken != "" {
		t.Errorf("TelegramBotToken = %q, want empty", c.TelegramBotToken)
	}
	if c.MCPServers != nil {
		t.Errorf("MCPServers = %#v, want nil", c.MCPServers)
	}

	// Paths derived off the default data dir.
	if c.AgentDB != "/app/data/agent_memory.sqlite3" {
		t.Errorf("AgentDB = %q, want %q", c.AgentDB, "/app/data/agent_memory.sqlite3")
	}
	if c.VectorDir != "/app/data/chromem" {
		t.Errorf("VectorDir = %q, want %q", c.VectorDir, "/app/data/chromem")
	}
	if c.SkillsDir != "/app/data/skills" {
		t.Errorf("SkillsDir = %q, want %q", c.SkillsDir, "/app/data/skills")
	}
	if c.SchedulerDB != "/app/data/scheduler.sqlite3" {
		t.Errorf("SchedulerDB = %q, want %q", c.SchedulerDB, "/app/data/scheduler.sqlite3")
	}

	// Provider is ollama, so no OpenAI chat-model default is applied, but the
	// api-mode still resolves (empty model does not contain "codex").
	if c.OpenAIChatModel != "" {
		t.Errorf("OpenAIChatModel = %q, want empty for ollama provider", c.OpenAIChatModel)
	}
	if c.OpenAIAPIMode != "chat_completions" {
		t.Errorf("OpenAIAPIMode = %q, want %q", c.OpenAIAPIMode, "chat_completions")
	}
}

func TestLoadOverrides(t *testing.T) {
	clearEnv(t)
	env := map[string]string{
		"BACKEND_PORT":               "9090",
		"DATA_DIR":                   "/data2",
		"LLM_PROVIDER":               "DigitalOcean",
		"OLLAMA_URL":                 "http://ol:1/",
		"OLLAMA_MODEL":               "mymodel",
		"OLLAMA_TIMEOUT":             "45.5",
		"OPENAI_API_KEY":             "sk-test",
		"OPENAI_BASE_URL":            "https://proxy/v1/",
		"OPENAI_CHAT_MODEL":          "gpt-4o",
		"OPENAI_TIMEOUT":             "99",
		"OPENAI_API_MODE":            "Chat_Completions",
		"OPENAI_REASONING_EFFORT":    "High",
		"AGENT_VECTOR_COLLECTION":    "mems2",
		"AGENT_DEDUP_DISTANCE":       "0.5",
		"OLLAMA_EMBED_MODEL":         "embed-a",
		"OPENAI_EMBED_MODEL":         "embed-b",
		"DIGITALOCEAN_API_KEY":       "do-key",
		"DIGITALOCEAN_BASE_URL":      "https://do/v1/",
		"DIGITALOCEAN_CHAT_MODEL":    "do-chat",
		"DIGITALOCEAN_EMBED_MODEL":   "do-embed",
		"DIGITALOCEAN_TIMEOUT":       "15",
		"SKILL_HTTP_TIMEOUT":         "10",
		"SKILL_SHELL_ENABLED":        "true",
		"SKILL_SSH_ENABLED":          "yes",
		"SKILL_SSH_PRIVATE_KEY":      "pem-data",
		"SKILL_SSH_DEFAULT_USER":     "admin",
		"SKILL_SSH_IDENTITY_FILE":    "/id",
		"AGENT_CONTEXT_TAIL":         "10",
		"AGENT_MEMORY_HITS":          "7",
		"AGENT_MAX_STEPS":            "50",
		"AGENT_PARALLEL_TOOLS":       "1",
		"AGENT_MAX_PARALLEL":         "8",
		"AUTO_MEMORY_EXTRACT":        "true",
		"AUTO_MEMORY_MAX_FACTS":      "3",
		"AUTO_MEMORY_MIN_ANSWER_LEN": "200",
		"SCHEDULER_TICK_SEC":         "30",
		"TELEGRAM_BOT_TOKEN":         "tok",
		"AUDIT_MAX_BLOB_BYTES":       "1024",
		"MCP_SERVERS":                "a=http://a, b=http://b",
		"AGENT_DB":                   "/x/db.sqlite",
		"AGENT_VECTOR_DIR":           "/x/vec",
		"SKILLS_DIR":                 "/x/skills",
		"SCHEDULER_DB":               "/x/sched.db",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}

	c := Load()

	if c.BackendPort != 9090 {
		t.Errorf("BackendPort = %d, want 9090", c.BackendPort)
	}
	if c.DataDir != "/data2" {
		t.Errorf("DataDir = %q, want %q", c.DataDir, "/data2")
	}
	if c.Provider != "digitalocean" {
		t.Errorf("Provider = %q, want %q (lowercased)", c.Provider, "digitalocean")
	}
	if c.OllamaURL != "http://ol:1" {
		t.Errorf("OllamaURL = %q, want %q (trailing slash trimmed)", c.OllamaURL, "http://ol:1")
	}
	if c.OllamaModel != "mymodel" {
		t.Errorf("OllamaModel = %q, want %q", c.OllamaModel, "mymodel")
	}
	if c.OllamaTimeoutSec != 45.5 {
		t.Errorf("OllamaTimeoutSec = %v, want 45.5", c.OllamaTimeoutSec)
	}
	if c.OpenAIAPIKey != "sk-test" {
		t.Errorf("OpenAIAPIKey = %q, want %q", c.OpenAIAPIKey, "sk-test")
	}
	if c.OpenAIBaseURL != "https://proxy/v1" {
		t.Errorf("OpenAIBaseURL = %q, want %q (trailing slash trimmed)", c.OpenAIBaseURL, "https://proxy/v1")
	}
	if c.OpenAIChatModel != "gpt-4o" {
		t.Errorf("OpenAIChatModel = %q, want %q", c.OpenAIChatModel, "gpt-4o")
	}
	if c.OpenAITimeoutSec != 99 {
		t.Errorf("OpenAITimeoutSec = %v, want 99", c.OpenAITimeoutSec)
	}
	if c.OpenAIAPIMode != "chat_completions" {
		t.Errorf("OpenAIAPIMode = %q, want %q (lowercased+trimmed)", c.OpenAIAPIMode, "chat_completions")
	}
	if c.OpenAIReasoning != "high" {
		t.Errorf("OpenAIReasoning = %q, want %q (lowercased)", c.OpenAIReasoning, "high")
	}
	if c.VectorCollection != "mems2" {
		t.Errorf("VectorCollection = %q, want %q", c.VectorCollection, "mems2")
	}
	if c.DedupDistance != 0.5 {
		t.Errorf("DedupDistance = %v, want 0.5", c.DedupDistance)
	}
	if c.OllamaEmbedModel != "embed-a" {
		t.Errorf("OllamaEmbedModel = %q, want %q", c.OllamaEmbedModel, "embed-a")
	}
	if c.OpenAIEmbedModel != "embed-b" {
		t.Errorf("OpenAIEmbedModel = %q, want %q", c.OpenAIEmbedModel, "embed-b")
	}
	if c.DigitalOceanAPIKey != "do-key" {
		t.Errorf("DigitalOceanAPIKey = %q, want %q", c.DigitalOceanAPIKey, "do-key")
	}
	if c.DigitalOceanBaseURL != "https://do/v1" {
		t.Errorf("DigitalOceanBaseURL = %q, want %q (trailing slash trimmed)", c.DigitalOceanBaseURL, "https://do/v1")
	}
	if c.DigitalOceanChatModel != "do-chat" {
		t.Errorf("DigitalOceanChatModel = %q, want %q", c.DigitalOceanChatModel, "do-chat")
	}
	if c.DigitalOceanEmbedModel != "do-embed" {
		t.Errorf("DigitalOceanEmbedModel = %q, want %q", c.DigitalOceanEmbedModel, "do-embed")
	}
	if c.DigitalOceanTimeoutSec != 15 {
		t.Errorf("DigitalOceanTimeoutSec = %v, want 15", c.DigitalOceanTimeoutSec)
	}
	if c.SkillHTTPTimeout != 10 {
		t.Errorf("SkillHTTPTimeout = %v, want 10", c.SkillHTTPTimeout)
	}
	if !c.SkillShellEnabled {
		t.Error("SkillShellEnabled = false, want true")
	}
	if !c.SkillSSHEnabled {
		t.Error("SkillSSHEnabled = false, want true (yes is truthy)")
	}
	if c.SkillSSHPrivKey != "pem-data" {
		t.Errorf("SkillSSHPrivKey = %q, want %q", c.SkillSSHPrivKey, "pem-data")
	}
	if c.SkillSSHDefaultUser != "admin" {
		t.Errorf("SkillSSHDefaultUser = %q, want %q", c.SkillSSHDefaultUser, "admin")
	}
	if c.SkillSSHIdentFile != "/id" {
		t.Errorf("SkillSSHIdentFile = %q, want %q", c.SkillSSHIdentFile, "/id")
	}
	if c.ContextTail != 10 {
		t.Errorf("ContextTail = %d, want 10", c.ContextTail)
	}
	if c.MemoryHits != 7 {
		t.Errorf("MemoryHits = %d, want 7", c.MemoryHits)
	}
	if c.AgentMaxSteps != 50 {
		t.Errorf("AgentMaxSteps = %d, want 50", c.AgentMaxSteps)
	}
	if !c.AgentParallelTools {
		t.Error("AgentParallelTools = false, want true (1 is truthy)")
	}
	if c.AgentMaxParallel != 8 {
		t.Errorf("AgentMaxParallel = %d, want 8", c.AgentMaxParallel)
	}
	if !c.AutoMemoryExtract {
		t.Error("AutoMemoryExtract = false, want true")
	}
	if c.AutoMemoryMaxFacts != 3 {
		t.Errorf("AutoMemoryMaxFacts = %d, want 3", c.AutoMemoryMaxFacts)
	}
	if c.AutoMemoryMinAnswerLen != 200 {
		t.Errorf("AutoMemoryMinAnswerLen = %d, want 200", c.AutoMemoryMinAnswerLen)
	}
	if c.SchedulerTickSec != 30 {
		t.Errorf("SchedulerTickSec = %d, want 30", c.SchedulerTickSec)
	}
	if c.TelegramBotToken != "tok" {
		t.Errorf("TelegramBotToken = %q, want %q", c.TelegramBotToken, "tok")
	}
	if c.AuditMaxBlobBytes != 1024 {
		t.Errorf("AuditMaxBlobBytes = %d, want 1024", c.AuditMaxBlobBytes)
	}
	wantServers := []string{"a=http://a", "b=http://b"}
	if !reflect.DeepEqual(c.MCPServers, wantServers) {
		t.Errorf("MCPServers = %#v, want %#v", c.MCPServers, wantServers)
	}
	if c.AgentDB != "/x/db.sqlite" {
		t.Errorf("AgentDB = %q, want %q (explicit override)", c.AgentDB, "/x/db.sqlite")
	}
	if c.VectorDir != "/x/vec" {
		t.Errorf("VectorDir = %q, want %q (explicit override)", c.VectorDir, "/x/vec")
	}
	if c.SkillsDir != "/x/skills" {
		t.Errorf("SkillsDir = %q, want %q (explicit override)", c.SkillsDir, "/x/skills")
	}
	if c.SchedulerDB != "/x/sched.db" {
		t.Errorf("SchedulerDB = %q, want %q (explicit override)", c.SchedulerDB, "/x/sched.db")
	}

	// PLAYGROUND_DISABLED / MCP_SERVER_DISABLED left cleared, so both stay on.
	if !c.PlaygroundEnabled {
		t.Error("PlaygroundEnabled = false, want true")
	}
	if !c.MCPServerEnabled {
		t.Error("MCPServerEnabled = false, want true")
	}
}

func TestProviderModelAPIModeResolution(t *testing.T) {
	tests := []struct {
		name      string
		provider  string
		chatModel string
		apiMode   string
		wantModel string
		wantMode  string
	}{
		{
			name:      "openai empty model defaults to gpt-4o-mini and chat mode",
			provider:  "openai",
			wantModel: "gpt-4o-mini",
			wantMode:  "chat_completions",
		},
		{
			name:      "openai-codex empty model defaults to gpt-5.3-codex and responses mode",
			provider:  "openai-codex",
			wantModel: "gpt-5.3-codex",
			wantMode:  "responses",
		},
		{
			name:      "codex alias defaults to gpt-5.3-codex and responses mode",
			provider:  "codex",
			wantModel: "gpt-5.3-codex",
			wantMode:  "responses",
		},
		{
			name:      "openai with explicit non-codex model keeps chat mode",
			provider:  "openai",
			chatModel: "gpt-4o",
			wantModel: "gpt-4o",
			wantMode:  "chat_completions",
		},
		{
			name:      "openai with explicit codex-containing model resolves to responses",
			provider:  "openai",
			chatModel: "my-codex-preview",
			wantModel: "my-codex-preview",
			wantMode:  "responses",
		},
		{
			name:      "explicit api mode overrides codex-model default",
			provider:  "openai-codex",
			apiMode:   "chat_completions",
			wantModel: "gpt-5.3-codex",
			wantMode:  "chat_completions",
		},
		{
			name:      "explicit responses mode respected for non-codex model",
			provider:  "openai",
			chatModel: "gpt-4o",
			apiMode:   "responses",
			wantModel: "gpt-4o",
			wantMode:  "responses",
		},
		{
			name:      "api mode is lowercased and trimmed",
			provider:  "openai",
			chatModel: "gpt-4o",
			apiMode:   "  RESPONSES  ",
			wantModel: "gpt-4o",
			wantMode:  "responses",
		},
		{
			name:      "ollama leaves openai model empty and defaults to chat mode",
			provider:  "ollama",
			wantModel: "",
			wantMode:  "chat_completions",
		},
		{
			name:      "provider is case-insensitive",
			provider:  "OpenAI-Codex",
			wantModel: "gpt-5.3-codex",
			wantMode:  "responses",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("LLM_PROVIDER", tt.provider)
			t.Setenv("OPENAI_CHAT_MODEL", tt.chatModel)
			t.Setenv("OPENAI_API_MODE", tt.apiMode)
			c := Load()
			if c.OpenAIChatModel != tt.wantModel {
				t.Errorf("OpenAIChatModel = %q, want %q", c.OpenAIChatModel, tt.wantModel)
			}
			if c.OpenAIAPIMode != tt.wantMode {
				t.Errorf("OpenAIAPIMode = %q, want %q", c.OpenAIAPIMode, tt.wantMode)
			}
		})
	}
}

// One key serves both opencode tiers, so the provider alias picks the default
// base URL and model; an explicit OPENCODE_BASE_URL/MODEL always wins.
func TestOpenCodeTierDefaults(t *testing.T) {
	tests := []struct {
		provider  string
		envBase   string
		envModel  string
		wantBase  string
		wantModel string
	}{
		{provider: "opencode", wantBase: "https://opencode.ai/zen/go/v1", wantModel: "kimi-k2.7-code"},
		{provider: "opencode-go", wantBase: "https://opencode.ai/zen/go/v1", wantModel: "kimi-k2.7-code"},
		{provider: "opencode-zen", wantBase: "https://opencode.ai/zen/v1", wantModel: "claude-sonnet-5"},
		{provider: "zen", wantBase: "https://opencode.ai/zen/v1", wantModel: "claude-sonnet-5"},
		{
			provider: "opencode", envBase: "https://relay.local/v1/", envModel: "glm-5.3",
			wantBase: "https://relay.local/v1", wantModel: "glm-5.3",
		},
		{
			provider: "zen", envBase: "https://relay.local/v1", envModel: "gpt-5.4-mini",
			wantBase: "https://relay.local/v1", wantModel: "gpt-5.4-mini",
		},
		// A non-opencode provider still gets a usable default, since the
		// fields are read unconditionally by BuildChat.
		{provider: "ollama", wantBase: "https://opencode.ai/zen/go/v1", wantModel: ""},
	}
	for _, tt := range tests {
		t.Run(tt.provider+"/"+tt.envBase, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("LLM_PROVIDER", tt.provider)
			t.Setenv("OPENCODE_BASE_URL", tt.envBase)
			t.Setenv("OPENCODE_CHAT_MODEL", tt.envModel)
			c := Load()
			if c.OpenCodeBaseURL != tt.wantBase {
				t.Errorf("OpenCodeBaseURL = %q, want %q", c.OpenCodeBaseURL, tt.wantBase)
			}
			if c.OpenCodeChatModel != tt.wantModel {
				t.Errorf("OpenCodeChatModel = %q, want %q", c.OpenCodeChatModel, tt.wantModel)
			}
		})
	}
}

// The key is accepted under three names so one .env can feed both this agent
// and other opencode-aware tools; the most specific name wins.
func TestOpenCodeAPIKeyFallbacks(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"primary", map[string]string{"OPENCODE_API_KEY": "sk-primary", "OPENCODE_GO_API_KEY": "sk-go"}, "sk-primary"},
		{"go fallback", map[string]string{"OPENCODE_GO_API_KEY": "sk-go", "OPENCODE_ZEN_API_KEY": "sk-zen"}, "sk-go"},
		{"zen fallback", map[string]string{"OPENCODE_ZEN_API_KEY": "sk-zen"}, "sk-zen"},
		{"unset", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if got := Load().OpenCodeAPIKey; got != tt.want {
				t.Errorf("OpenCodeAPIKey = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOpenCodeSessionAndTimeoutOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv("LLM_PROVIDER", "opencode")
	t.Setenv("OPENCODE_SESSION_ID", "  ses_fixed  ")
	t.Setenv("OPENCODE_TIMEOUT", "300")
	c := Load()
	if c.OpenCodeSessionID != "ses_fixed" {
		t.Errorf("OpenCodeSessionID = %q, want it trimmed", c.OpenCodeSessionID)
	}
	if c.OpenCodeTimeoutSec != 300 {
		t.Errorf("OpenCodeTimeoutSec = %v, want 300", c.OpenCodeTimeoutSec)
	}
}

func TestEmbedProviderOverride(t *testing.T) {
	clearEnv(t)
	t.Setenv("LLM_PROVIDER", "opencode")
	t.Setenv("EMBED_PROVIDER", " OpenAI ")
	if got := Load().EmbedProvider; got != "openai" {
		t.Errorf("EmbedProvider = %q, want %q", got, "openai")
	}
}

func TestNewFeatureDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("DATA_DIR", "/d")
	c := Load()
	if c.SkillShellSandbox != "none" || c.SkillSSHHostKeyPolicy != "accept-new" || c.SkillSSHKnownHosts != "/d/ssh_known_hosts" {
		t.Fatalf("sandbox=%q policy=%q known_hosts=%q", c.SkillShellSandbox, c.SkillSSHHostKeyPolicy, c.SkillSSHKnownHosts)
	}
	if c.MCPConnectWait != 10 || c.MCPRefreshSec != 300 || c.MemoryDefaultTTLDays != 0 {
		t.Fatalf("mcp wait=%v refresh=%v ttl=%v", c.MCPConnectWait, c.MCPRefreshSec, c.MemoryDefaultTTLDays)
	}
	t.Setenv("SKILL_SHELL_SANDBOX", " BWRAP ")
	t.Setenv("SKILL_SSH_HOST_KEY_POLICY", "Strict")
	t.Setenv("MEMORY_DEFAULT_TTL_DAYS", "30")
	c = Load()
	if c.SkillShellSandbox != "bwrap" || c.SkillSSHHostKeyPolicy != "strict" || c.MemoryDefaultTTLDays != 30 {
		t.Fatalf("overrides: %q %q %v", c.SkillShellSandbox, c.SkillSSHHostKeyPolicy, c.MemoryDefaultTTLDays)
	}
}

func TestSkillSetConfig(t *testing.T) {
	clearEnv(t)
	t.Setenv("DATA_DIR", "/d")
	c := Load()
	if c.SkillWorkspaceDir != "/d/workspace" || c.SkillWorkspaceMaxMB != 100 || c.NotifySMTPPort != 587 || c.SkillGitHubToken != "" {
		t.Fatalf("defaults: %q %v %d %q", c.SkillWorkspaceDir, c.SkillWorkspaceMaxMB, c.NotifySMTPPort, c.SkillGitHubToken)
	}
	t.Setenv("GITHUB_TOKEN", " gh-fallback ")
	t.Setenv("NOTIFY_TELEGRAM_CHATS", "1, 2")
	t.Setenv("NOTIFY_WEBHOOKS", "ops=https://h.example/x")
	c = Load()
	if c.SkillGitHubToken != "gh-fallback" || !slices.Equal(c.NotifyTelegramChats, []string{"1", "2"}) || c.NotifyWebhooks[0] != "ops=https://h.example/x" {
		t.Fatalf("overrides: %q %v %v", c.SkillGitHubToken, c.NotifyTelegramChats, c.NotifyWebhooks)
	}
	t.Setenv("SKILL_GITHUB_TOKEN", "own")
	if Load().SkillGitHubToken != "own" {
		t.Fatal("SKILL_GITHUB_TOKEN must win over GITHUB_TOKEN")
	}
}

func TestAgentToolMode(t *testing.T) {
	clearEnv(t)
	if got := Load().AgentToolMode; got != "auto" {
		t.Fatalf("default AgentToolMode = %q, want auto", got)
	}
	t.Setenv("AGENT_TOOL_MODE", " Envelope ")
	if got := Load().AgentToolMode; got != "envelope" {
		t.Fatalf("AgentToolMode = %q, want envelope", got)
	}
}

func TestAccessControlLists(t *testing.T) {
	clearEnv(t)
	if c := Load(); c.AllowedHosts != nil || c.CORSAllowedOrigins != nil || c.APIToken != "" {
		t.Fatalf("defaults: hosts=%v origins=%v token=%q, want all empty", c.AllowedHosts, c.CORSAllowedOrigins, c.APIToken)
	}
	t.Setenv("GATEWAY_ALLOWED_HOSTS", " agent.example.org , ,box.lan ")
	t.Setenv("GATEWAY_API_TOKEN", "  tok  ")
	c := Load()
	if !slices.Equal(c.AllowedHosts, []string{"agent.example.org", "box.lan"}) {
		t.Errorf("AllowedHosts = %q", c.AllowedHosts)
	}
	if c.APIToken != "tok" {
		t.Errorf("APIToken = %q, want trimmed", c.APIToken)
	}
}

func TestFirstOf(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"", "", ""}, ""},
		{[]string{"a", "b"}, "a"},
		{[]string{"", "b", "c"}, "b"},
	}
	for _, c := range cases {
		if got := firstOf(c.in...); got != c.want {
			t.Errorf("firstOf(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPathDerivation(t *testing.T) {
	tests := []struct {
		name          string
		dataDir       string
		agentDB       string
		vectorDir     string
		skillsDir     string
		schedulerDB   string
		wantDataDir   string
		wantAgentDB   string
		wantVectorDir string
		wantSkillsDir string
		wantSchedDB   string
	}{
		{
			name:          "default data dir drives all paths",
			wantDataDir:   "/app/data",
			wantAgentDB:   "/app/data/agent_memory.sqlite3",
			wantVectorDir: "/app/data/chromem",
			wantSkillsDir: "/app/data/skills",
			wantSchedDB:   "/app/data/scheduler.sqlite3",
		},
		{
			name:          "custom data dir flows through to derived paths",
			dataDir:       "/srv/omega",
			wantDataDir:   "/srv/omega",
			wantAgentDB:   "/srv/omega/agent_memory.sqlite3",
			wantVectorDir: "/srv/omega/chromem",
			wantSkillsDir: "/srv/omega/skills",
			wantSchedDB:   "/srv/omega/scheduler.sqlite3",
		},
		{
			name:          "explicit paths override data-dir derivation",
			dataDir:       "/srv/omega",
			agentDB:       "/db/agent.sqlite",
			vectorDir:     "/vec/store",
			skillsDir:     "/opt/skills",
			schedulerDB:   "/db/sched.sqlite",
			wantDataDir:   "/srv/omega",
			wantAgentDB:   "/db/agent.sqlite",
			wantVectorDir: "/vec/store",
			wantSkillsDir: "/opt/skills",
			wantSchedDB:   "/db/sched.sqlite",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("DATA_DIR", tt.dataDir)
			t.Setenv("AGENT_DB", tt.agentDB)
			t.Setenv("AGENT_VECTOR_DIR", tt.vectorDir)
			t.Setenv("SKILLS_DIR", tt.skillsDir)
			t.Setenv("SCHEDULER_DB", tt.schedulerDB)
			c := Load()
			if c.DataDir != tt.wantDataDir {
				t.Errorf("DataDir = %q, want %q", c.DataDir, tt.wantDataDir)
			}
			if c.AgentDB != tt.wantAgentDB {
				t.Errorf("AgentDB = %q, want %q", c.AgentDB, tt.wantAgentDB)
			}
			if c.VectorDir != tt.wantVectorDir {
				t.Errorf("VectorDir = %q, want %q", c.VectorDir, tt.wantVectorDir)
			}
			if c.SkillsDir != tt.wantSkillsDir {
				t.Errorf("SkillsDir = %q, want %q", c.SkillsDir, tt.wantSkillsDir)
			}
			if c.SchedulerDB != tt.wantSchedDB {
				t.Errorf("SchedulerDB = %q, want %q", c.SchedulerDB, tt.wantSchedDB)
			}
		})
	}
}

func TestInvertedToggles(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		enabled bool
	}{
		{name: "unset means enabled", value: "", enabled: true},
		{name: "true disables", value: "true", enabled: false},
		{name: "one disables", value: "1", enabled: false},
		{name: "yes disables", value: "yes", enabled: false},
		{name: "mixed-case true disables", value: "TRUE", enabled: false},
		{name: "false leaves enabled", value: "false", enabled: true},
		{name: "zero leaves enabled", value: "0", enabled: true},
		{name: "non-truthy string leaves enabled", value: "maybe", enabled: true},
	}
	for _, tt := range tests {
		t.Run("playground/"+tt.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("PLAYGROUND_DISABLED", tt.value)
			c := Load()
			if c.PlaygroundEnabled != tt.enabled {
				t.Errorf("PlaygroundEnabled = %v, want %v (PLAYGROUND_DISABLED=%q)", c.PlaygroundEnabled, tt.enabled, tt.value)
			}
		})
		t.Run("mcp/"+tt.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("MCP_SERVER_DISABLED", tt.value)
			c := Load()
			if c.MCPServerEnabled != tt.enabled {
				t.Errorf("MCPServerEnabled = %v, want %v (MCP_SERVER_DISABLED=%q)", c.MCPServerEnabled, tt.enabled, tt.value)
			}
		})
	}
}

// SKILL_ALLOW_PRIVATE_NETWORKS defaults to true (LAN administration is the
// main use case); only an explicit negative makes outbound skills refuse
// loopback and private ranges.
func TestSkillAllowPrivateNetworks(t *testing.T) {
	tests := []struct {
		value string
		block bool
	}{
		{"", false},
		{"true", false},
		{"1", false},
		{"maybe", false},
		{"false", true},
		{"FALSE", true},
		{"0", true},
		{"no", true},
		{"off", true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("SKILL_ALLOW_PRIVATE_NETWORKS", tt.value)
			c := Load()
			if c.SkillBlockPrivateNetworks != tt.block {
				t.Errorf("SkillBlockPrivateNetworks = %v, want %v (SKILL_ALLOW_PRIVATE_NETWORKS=%q)",
					c.SkillBlockPrivateNetworks, tt.block, tt.value)
			}
		})
	}
}

// A "disable" switch that does not understand "on" fails open: the operator
// believes the playground / MCP server is off while it keeps serving.
func TestDisableSwitchesAcceptOn(t *testing.T) {
	clearEnv(t)
	t.Setenv("PLAYGROUND_DISABLED", "on")
	t.Setenv("MCP_SERVER_DISABLED", "On")
	c := Load()
	if c.PlaygroundEnabled || c.MCPServerEnabled {
		t.Fatalf("playground=%v mcp=%v, want both disabled by \"on\"", c.PlaygroundEnabled, c.MCPServerEnabled)
	}
}

func TestIsTruthy(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"true", true},
		{"TRUE", true},
		{"True", true},
		{"1", true},
		{"yes", true},
		{"YES", true},
		{"  yes  ", true},
		{" TrUe ", true},
		{"false", false},
		{"0", false},
		{"no", false},
		{"", false},
		{"y", false},
		{"on", true},
		{" ON ", true},
		{"off", false},
		{"2", false},
		{"truthy", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := isTruthy(tt.in); got != tt.want {
				t.Errorf("isTruthy(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestSplitCSV(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "empty is nil", in: "", want: nil},
		{name: "whitespace only is nil", in: "   ", want: nil},
		{name: "single value", in: "a", want: []string{"a"}},
		{name: "multiple values", in: "a,b,c", want: []string{"a", "b", "c"}},
		{name: "values are trimmed", in: " a , b ,c ", want: []string{"a", "b", "c"}},
		{name: "empty entries dropped", in: "a,,b", want: []string{"a", "b"}},
		{name: "leading and trailing separators dropped", in: ",a,", want: []string{"a"}},
		{name: "only separator yields empty non-nil slice", in: ",", want: []string{}},
		{name: "separators and spaces yield empty non-nil slice", in: " , , ", want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitCSV(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("splitCSV(%q) = %#v, want %#v", tt.in, got, tt.want)
			}
		})
	}
}

func TestAtoiOr(t *testing.T) {
	tests := []struct {
		name string
		in   string
		def  int
		want int
	}{
		{name: "empty uses default", in: "", def: 8000, want: 8000},
		{name: "valid positive", in: "42", def: 8000, want: 42},
		{name: "zero", in: "0", def: 8000, want: 0},
		{name: "negative", in: "-5", def: 8000, want: -5},
		{name: "non-numeric uses default", in: "abc", def: 8000, want: 8000},
		{name: "float string uses default", in: "3.14", def: 8000, want: 8000},
		{name: "surrounding spaces use default", in: " 5 ", def: 8000, want: 8000},
		{name: "trailing junk uses default", in: "12abc", def: 8000, want: 8000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := atoiOr(tt.in, tt.def); got != tt.want {
				t.Errorf("atoiOr(%q, %d) = %d, want %d", tt.in, tt.def, got, tt.want)
			}
		})
	}
}

func TestAtofOr(t *testing.T) {
	tests := []struct {
		name string
		in   string
		def  float64
		want float64
	}{
		{name: "empty uses default", in: "", def: 0.08, want: 0.08},
		{name: "valid decimal", in: "0.5", def: 0.08, want: 0.5},
		{name: "integer string", in: "1", def: 0.08, want: 1},
		{name: "negative", in: "-2.5", def: 0.08, want: -2.5},
		{name: "scientific notation", in: "1e3", def: 0.08, want: 1000},
		{name: "non-numeric uses default", in: "abc", def: 0.08, want: 0.08},
		{name: "trailing junk uses default", in: "1.5x", def: 0.08, want: 0.08},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := atofOr(tt.in, tt.def); got != tt.want {
				t.Errorf("atofOr(%q, %v) = %v, want %v", tt.in, tt.def, got, tt.want)
			}
		})
	}
}

func TestChatModelOverride(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		env      map[string]string
		want     func(Config) string
		wantVal  string
	}{
		{
			name: "CHAT_MODEL beats the provider default", provider: "opencode",
			env:  map[string]string{"CHAT_MODEL": "kimi-k3"},
			want: func(c Config) string { return c.OpenCodeChatModel }, wantVal: "kimi-k3",
		},
		{
			name: "the provider variable beats CHAT_MODEL", provider: "opencode",
			env:  map[string]string{"CHAT_MODEL": "kimi-k3", "OPENCODE_CHAT_MODEL": "glm-5.3"},
			want: func(c Config) string { return c.OpenCodeChatModel }, wantVal: "glm-5.3",
		},
		{
			name: "applies to openai", provider: "openai",
			env:  map[string]string{"CHAT_MODEL": "gpt-4.1"},
			want: func(c Config) string { return c.OpenAIChatModel }, wantVal: "gpt-4.1",
		},
		{
			name: "applies to digitalocean", provider: "digitalocean",
			env:  map[string]string{"CHAT_MODEL": "openai-gpt-oss-120b"},
			want: func(c Config) string { return c.DigitalOceanChatModel }, wantVal: "openai-gpt-oss-120b",
		},
		{
			name: "falls through to ollama", provider: "ollama",
			env:  map[string]string{"CHAT_MODEL": "qwen3:8b"},
			want: func(c Config) string { return c.OllamaModel }, wantVal: "qwen3:8b",
		},
		{
			// A codex-named override must still select the /responses API.
			name: "override drives api mode", provider: "openai",
			env:  map[string]string{"CHAT_MODEL": "gpt-5.3-codex"},
			want: func(c Config) string { return c.OpenAIAPIMode }, wantVal: "responses",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LLM_PROVIDER", tc.provider)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c := Load()
			if got := tc.want(c); got != tc.wantVal {
				t.Fatalf("got %q, want %q", got, tc.wantVal)
			}
		})
	}
}

func TestOpenAPIPerNameEnv(t *testing.T) {
	t.Setenv("SKILL_OPENAPI", "github=https://x/spec.json, my-billing.v2=specs/b.yaml,broken,=nope")
	t.Setenv("SKILL_OPENAPI_GITHUB_AUTH", "Bearer abc")
	t.Setenv("SKILL_OPENAPI_MY_BILLING_V2_AUTH", "X-Api-Key: k")
	t.Setenv("SKILL_OPENAPI_MY_BILLING_V2_BASE_URL", " https://billing.test/v2 ")
	c := Load()
	if len(c.SkillOpenAPI) != 4 {
		t.Fatalf("entries %v", c.SkillOpenAPI)
	}
	if c.SkillOpenAPIAuth["github"] != "Bearer abc" || c.SkillOpenAPIAuth["my-billing.v2"] != "X-Api-Key: k" || len(c.SkillOpenAPIAuth) != 2 {
		t.Fatalf("auth %v", c.SkillOpenAPIAuth)
	}
	if c.SkillOpenAPIBaseURL["my-billing.v2"] != "https://billing.test/v2" || len(c.SkillOpenAPIBaseURL) != 1 {
		t.Fatalf("base %v", c.SkillOpenAPIBaseURL)
	}
}

func TestOpenCodeLimits(t *testing.T) {
	clearEnv(t)
	c := Load()
	if c.OpenCodeLimit5H != 0 || c.OpenCodeLimitWeekly != 0 || c.OpenCodeLimitMonthly != 0 {
		t.Fatalf("limits default to %v/%v/%v, want 0 (unknown)", c.OpenCodeLimit5H, c.OpenCodeLimitWeekly, c.OpenCodeLimitMonthly)
	}
	t.Setenv("OPENCODE_LIMIT_5H", "12.5")
	t.Setenv("OPENCODE_LIMIT_WEEKLY", "30")
	t.Setenv("OPENCODE_LIMIT_MONTHLY", "not-a-number")
	c = Load()
	if c.OpenCodeLimit5H != 12.5 || c.OpenCodeLimitWeekly != 30 {
		t.Errorf("limits = %v/%v, want 12.5/30", c.OpenCodeLimit5H, c.OpenCodeLimitWeekly)
	}
	if c.OpenCodeLimitMonthly != 0 {
		t.Errorf("garbage OPENCODE_LIMIT_MONTHLY = %v, want 0", c.OpenCodeLimitMonthly)
	}
}

func TestFallbackChatConfig(t *testing.T) {
	clearEnv(t)
	t.Setenv("LLM_PROVIDER", "opencode")
	c := Load()
	if fcs := c.FallbackChatConfigs(); len(fcs) != 0 {
		t.Fatal("fallback configured without FALLBACK_PROVIDER")
	}
	if c.FallbackCooldownSec != 300 {
		t.Fatalf("default cooldown = %v", c.FallbackCooldownSec)
	}

	cases := []struct {
		provider, model, baseEnv string
		check                    func(t *testing.T, fc Config)
	}{
		{"opencode-zen", "", "", func(t *testing.T, fc Config) {
			if fc.OpenCodeChatModel != defaultOpenCodeZenModel || fc.OpenCodeBaseURL != "https://opencode.ai/zen/v1" {
				t.Errorf("zen fallback: %s @ %s", fc.OpenCodeChatModel, fc.OpenCodeBaseURL)
			}
		}},
		{"zen", "", "https://relay.example/v1", func(t *testing.T, fc Config) {
			if fc.OpenCodeBaseURL != "https://relay.example/v1" {
				t.Errorf("explicit OPENCODE_BASE_URL not kept: %s", fc.OpenCodeBaseURL)
			}
		}},
		{"opencode", "glm-5", "", func(t *testing.T, fc Config) {
			if fc.OpenCodeChatModel != "glm-5" || fc.OpenCodeBaseURL != "https://opencode.ai/zen/go/v1" {
				t.Errorf("go fallback: %s @ %s", fc.OpenCodeChatModel, fc.OpenCodeBaseURL)
			}
		}},
		{"ollama", "qwen3:8b", "", func(t *testing.T, fc Config) {
			if fc.OllamaModel != "qwen3:8b" {
				t.Errorf("ollama model = %s", fc.OllamaModel)
			}
		}},
		{"ollama", "", "", func(t *testing.T, fc Config) {
			if fc.OllamaModel != "llama3:latest" {
				t.Errorf("ollama default model = %s", fc.OllamaModel)
			}
		}},
		{"openai", "", "", func(t *testing.T, fc Config) {
			if fc.OpenAIChatModel != defaultOpenAIModel || fc.OpenAIAPIMode != "chat_completions" {
				t.Errorf("openai: %s %s", fc.OpenAIChatModel, fc.OpenAIAPIMode)
			}
		}},
		{"codex", "", "", func(t *testing.T, fc Config) {
			if fc.OpenAIChatModel != defaultCodexModel || fc.OpenAIAPIMode != "responses" {
				t.Errorf("codex: %s %s", fc.OpenAIChatModel, fc.OpenAIAPIMode)
			}
		}},
		{"do", "", "", func(t *testing.T, fc Config) {
			if fc.DigitalOceanChatModel != defaultDigitalOceanModel {
				t.Errorf("do: %s", fc.DigitalOceanChatModel)
			}
		}},
	}
	for _, tc := range cases {
		clearEnv(t)
		t.Setenv("LLM_PROVIDER", "opencode")
		t.Setenv("CHAT_MODEL", "kimi-k3")
		t.Setenv("FALLBACK_PROVIDER", " "+strings.ToUpper(tc.provider)+" ")
		t.Setenv("FALLBACK_CHAT_MODEL", tc.model)
		t.Setenv("FALLBACK_COOLDOWN_SEC", "60")
		if tc.baseEnv != "" {
			t.Setenv("OPENCODE_BASE_URL", tc.baseEnv)
		}
		c := Load()
		fcs := c.FallbackChatConfigs()
		if len(fcs) != 1 || fcs[0].Provider != tc.provider || c.FallbackCooldownSec != 60 {
			t.Fatalf("%s: configs=%d cooldown=%v", tc.provider, len(fcs), c.FallbackCooldownSec)
		}
		fc := fcs[0]
		if c.Provider != "opencode" || c.OpenCodeChatModel != "kimi-k3" {
			t.Fatalf("%s: primary config changed: %s %s", tc.provider, c.Provider, c.OpenCodeChatModel)
		}
		tc.check(t, fc)
	}
}

func TestFallbackChainConfig(t *testing.T) {
	clearEnv(t)
	t.Setenv("LLM_PROVIDER", "opencode")
	t.Setenv("FALLBACK_PROVIDER", "opencode-zen, Ollama")
	t.Setenv("FALLBACK_CHAT_MODEL", ",qwen3:8b")
	fcs := Load().FallbackChatConfigs()
	if len(fcs) != 2 {
		t.Fatalf("configs = %d", len(fcs))
	}
	if fcs[0].Provider != "opencode-zen" || fcs[0].OpenCodeChatModel != defaultOpenCodeZenModel {
		t.Errorf("first: %s %s", fcs[0].Provider, fcs[0].OpenCodeChatModel)
	}
	if fcs[1].Provider != "ollama" || fcs[1].OllamaModel != "qwen3:8b" {
		t.Errorf("second: %s %s", fcs[1].Provider, fcs[1].OllamaModel)
	}
	// Fewer models than providers: the rest get defaults.
	t.Setenv("FALLBACK_CHAT_MODEL", "")
	if fcs := Load().FallbackChatConfigs(); fcs[1].OllamaModel != "llama3:latest" {
		t.Errorf("default ollama model = %s", fcs[1].OllamaModel)
	}
}

func TestBackgroundAlertsGuardSTTConfig(t *testing.T) {
	clearEnv(t)
	c := Load()
	if _, ok := c.BackgroundChatConfig(); ok {
		t.Error("background configured by default")
	}
	if !slices.Equal(c.AlertQuotaThresholds, []float64{80, 95}) || !c.AlertFallback || c.AlertChat() != "" {
		t.Errorf("alert defaults: %v %v %q", c.AlertQuotaThresholds, c.AlertFallback, c.AlertChat())
	}
	if c.SchedulerQuotaGuardPct != 0 || c.SchedulerQuotaGuardAction != "fallback" {
		t.Errorf("guard defaults: %v %q", c.SchedulerQuotaGuardPct, c.SchedulerQuotaGuardAction)
	}
	if c.STTBaseURL != "" || c.STTModel != "whisper-1" || c.STTTimeoutSec != 120 {
		t.Errorf("stt defaults: %q %q %v", c.STTBaseURL, c.STTModel, c.STTTimeoutSec)
	}

	t.Setenv("LLM_PROVIDER", "opencode")
	t.Setenv("BACKGROUND_PROVIDER", "Ollama")
	t.Setenv("BACKGROUND_CHAT_MODEL", "qwen3:4b")
	t.Setenv("NOTIFY_TELEGRAM_DEFAULT_CHAT", "111")
	t.Setenv("ALERT_QUOTA_THRESHOLDS", "95, 50%, junk, -3")
	t.Setenv("ALERT_FALLBACK", "off")
	t.Setenv("SCHEDULER_QUOTA_GUARD_PCT", "90")
	t.Setenv("SCHEDULER_QUOTA_GUARD_ACTION", " SKIP ")
	t.Setenv("STT_BASE_URL", "https://api.groq.com/openai/v1/")
	t.Setenv("STT_MODEL", "whisper-large-v3")
	c = Load()
	bc, ok := c.BackgroundChatConfig()
	if !ok || bc.Provider != "ollama" || bc.OllamaModel != "qwen3:4b" || c.Provider != "opencode" {
		t.Errorf("background: %v %s %s", ok, bc.Provider, bc.OllamaModel)
	}
	if !slices.Equal(c.AlertQuotaThresholds, []float64{50, 95}) || c.AlertFallback {
		t.Errorf("alerts: %v %v", c.AlertQuotaThresholds, c.AlertFallback)
	}
	if c.AlertChat() != "111" {
		t.Errorf("alert chat falls back to the notify default: %q", c.AlertChat())
	}
	t.Setenv("ALERT_TELEGRAM_CHAT", "222")
	if Load().AlertChat() != "222" {
		t.Error("ALERT_TELEGRAM_CHAT not preferred")
	}
	if c.SchedulerQuotaGuardPct != 90 || c.SchedulerQuotaGuardAction != "skip" {
		t.Errorf("guard: %v %q", c.SchedulerQuotaGuardPct, c.SchedulerQuotaGuardAction)
	}
	if c.STTBaseURL != "https://api.groq.com/openai/v1" || c.STTModel != "whisper-large-v3" {
		t.Errorf("stt: %q %q", c.STTBaseURL, c.STTModel)
	}
}
