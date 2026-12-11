package summary

import (
	"context"
	"fmt"
	"net/http"

	"google.golang.org/genai"
)

// geminiProvider is one Vertex AI (express mode) client shared by all Gemini
// models in the list.
type geminiProvider struct {
	client *genai.Client
}

func newGeminiProvider(ctx context.Context, apiKey string, httpClient *http.Client) (*geminiProvider, error) {
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     apiKey,
		Backend:    genai.BackendVertexAI,
		HTTPClient: httpClient, // nil lets the SDK make its own
	})
	if err != nil {
		return nil, err
	}
	return &geminiProvider{client: client}, nil
}

func (p *geminiProvider) model(name string, level thinkingLevel) *geminiModel {
	return &geminiModel{client: p.client, name: name, config: geminiConfig(level)}
}

type geminiModel struct {
	client *genai.Client
	name   string
	config *genai.GenerateContentConfig
}

// geminiConfig builds the request settings for a thinking level.
func geminiConfig(level thinkingLevel) *genai.GenerateContentConfig {
	temperature := float32(0.7)
	config := &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(systemInstruction, genai.RoleUser),
		Temperature:       &temperature,
		MaxOutputTokens:   8192,
	}

	var thinking genai.ThinkingLevel
	switch level {
	case levelMinimal:
		thinking = genai.ThinkingLevelMinimal
	case levelLow:
		thinking = genai.ThinkingLevelLow
	case levelMedium:
		thinking = genai.ThinkingLevelMedium
	case levelHigh:
		thinking = genai.ThinkingLevelHigh
	}
	if thinking != "" {
		config.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: thinking}
	}
	return config
}

func (m *geminiModel) generate(ctx context.Context, pdf []byte) (string, error) {
	// The PDF goes inline (Vertex AI express mode has no Files API).
	contents := []*genai.Content{{
		Role: genai.RoleUser,
		Parts: []*genai.Part{
			{InlineData: &genai.Blob{Data: pdf, MIMEType: "application/pdf"}},
			{Text: userPrompt},
		},
	}}

	resp, err := m.client.Models.GenerateContent(ctx, m.name, contents, m.config)
	if err != nil {
		return "", fmt.Errorf("error generating summary with model %s: %w", m.name, err)
	}
	return resp.Text(), nil
}

// warmURL is the host the express-mode client talks to.
func (m *geminiModel) warmURL() string {
	return "https://aiplatform.googleapis.com/"
}
