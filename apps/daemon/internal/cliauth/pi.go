package cliauth

// PiCredentialEnv names common built-in Pi provider credentials. Native
// discussions may inherit them, while named connections supply their own key.
var PiCredentialEnv = []string{
	"OPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "GEMINI_API_KEY",
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_OAUTH_TOKEN",
	"DEEPSEEK_API_KEY", "OPENROUTER_API_KEY", "ZAI_API_KEY", "ZAI_CODING_CN_API_KEY",
}
