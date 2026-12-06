package provider

import (
	"errors"
	"fmt"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/config"
)

// Build creates the adapter for every configured provider. Keys are read from the environment variable each provider
// names, never from the configuration file, so the file can be committed and shared. A variable that is named but empty
// is an error at start-up: finding out on the first request that a key is missing is a worse place to find out.
func Build(cfgs []config.Provider, getenv func(string) string) (map[string]chat.Provider, error) {
	out := make(map[string]chat.Provider, len(cfgs))
	var errs []error
	for _, c := range cfgs {
		var key string
		if c.APIKeyEnv != "" {
			if key = getenv(c.APIKeyEnv); key == "" {
				errs = append(errs, fmt.Errorf("provider %q: the environment variable %s is not set", c.Name, c.APIKeyEnv))
				continue
			}
		}
		switch c.Type {
		case config.ProviderTypeOpenAI:
			out[c.Name] = NewOpenAI(OpenAIOptions{
				Name: c.Name, BaseURL: c.BaseURL, APIKey: key,
				RequestTimeout: c.RequestTimeout.Duration, StreamIdleTimeout: c.StreamIdleTimeout.Duration,
			})
		case config.ProviderTypeAnthropic:
			out[c.Name] = NewAnthropic(AnthropicOptions{
				Name: c.Name, BaseURL: c.BaseURL, APIKey: key, DefaultMaxTokens: c.DefaultMaxTokens,
				RequestTimeout: c.RequestTimeout.Duration, StreamIdleTimeout: c.StreamIdleTimeout.Duration,
			})
		default:
			errs = append(errs, fmt.Errorf("provider %q: unknown type %q", c.Name, c.Type))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}
