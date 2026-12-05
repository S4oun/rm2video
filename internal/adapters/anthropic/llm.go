package anthropic

import "rm2video/internal/adapters/llmkit"

// NewAnalyzer builds a story analyzer on the Claude API, validating against
// contracts/story_bible.schema.json.
func NewAnalyzer(api *Client) (*llmkit.Analyzer, error) { return llmkit.NewAnalyzer(api) }

// NewScreenwriter builds a screenwriter on the Claude API, validating
// against contracts/scenes.schema.json.
func NewScreenwriter(api *Client) (*llmkit.Screenwriter, error) { return llmkit.NewScreenwriter(api) }
