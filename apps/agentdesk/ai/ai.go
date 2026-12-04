// Package ai wraps the Claude API for agentdesk: pitch drafts, the morning
// brief, offer reviews and turning pasted news into structured signals.
// Without ANTHROPIC_API_KEY the client reports Enabled() == false and the
// app falls back to templates and rule-based output.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// DefaultModel is the Claude model used unless AGENTDESK_MODEL overrides it.
const DefaultModel = "claude-opus-5-5"

var ErrDisabled = errors.New("AI is not configured: set ANTHROPIC_API_KEY")

type Client struct {
	c       *anthropic.Client
	model   string
	enabled bool
}

// New builds a client from the environment.
func New() *Client {
	model := os.Getenv("AGENTDESK_MODEL")
	if model == "" {
		model = DefaultModel
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		return &Client{model: model}
	}
	return newClient(model, option.WithAPIKey(key))
}

func newClient(model string, opts ...option.RequestOption) *Client {
	c := anthropic.NewClient(opts...)
	return &Client{c: &c, model: model, enabled: true}
}

func (c *Client) Enabled() bool { return c != nil && c.enabled }
func (c *Client) Model() string { return c.model }

const system = `You are the assistant inside agentdesk, a workspace for licensed football (soccer) agents.
You write for the agent, who is busy and reads on a phone between calls.
Be concrete and brief. Use the facts given; never invent statistics, fees, injuries or quotes.
If something important is missing, say what is missing in one line.
Write in plain text without markdown headings.`

// ask sends one prompt and returns the text answer.
func (c *Client) ask(ctx context.Context, prompt string, effort anthropic.BetaOutputConfigEffort, format any) (string, error) {
	if !c.Enabled() {
		return "", ErrDisabled
	}
	params := anthropic.BetaMessageNewParams{
		Model:        c.model,
		MaxTokens:    16000,
		System:       []anthropic.BetaTextBlockParam{{Text: system}},
		Messages:     []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(prompt))},
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: effort},
		// Re-serve a policy decline on a fallback model inside the same call.
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
	}
	if format != nil {
		params.OutputConfig.Format = anthropic.BetaJSONOutputFormatParam{Schema: format}
	}
	resp, err := c.c.Beta.Messages.New(ctx, params)
	if err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			return "", fmt.Errorf("claude API error %d: %s", apiErr.StatusCode, apiErr.Error())
		}
		return "", err
	}
	if resp.StopReason == anthropic.BetaStopReasonRefusal {
		return "", errors.New("Claude declined this request")
	}
	var sb strings.Builder
	for _, b := range resp.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			sb.WriteString(t.Text)
		}
	}
	return strings.TrimSpace(sb.String()), nil
}

// Pitch drafts a short outreach message to a club about a player.
func (c *Client) Pitch(ctx context.Context, facts string) (string, error) {
	return c.ask(ctx, `Draft a short pitch email (under 150 words) from the agent to the club contact below, proposing the player for the stated need.
Lead with why the player fits this club's situation right now. End with one clear next step. Sign with the agent's name.

`+facts, anthropic.BetaOutputConfigEffortLow, nil)
}

// Brief writes the transfer-window morning brief from today's matches,
// signals and compliance alerts.
func (c *Client) Brief(ctx context.Context, facts string) (string, error) {
	return c.ask(ctx, `Write today's morning brief for the agent: at most 8 short bullet lines starting with "- ".
Order: urgent compliance items, then the best 3-5 player-club opportunities with the one-line reason and who to call, then anything to watch.

`+facts, anthropic.BetaOutputConfigEffortMedium, nil)
}

// ReviewOffer gives clause-by-clause notes on an offer from the player's side.
func (c *Client) ReviewOffer(ctx context.Context, facts string) (string, error) {
	return c.ask(ctx, `Review this offer for the agent, acting for the side named in "representing".
Give: 1) a two-line verdict, 2) red flags and missing clauses as "- " bullets, 3) up to three counter-proposals with numbers.
This is negotiation support, not legal advice; say so in one short line at the end.

`+facts, anthropic.BetaOutputConfigEffortHigh, nil)
}

// ExtractedSignal is one club news item pulled out of pasted text.
type ExtractedSignal struct {
	Club     string `json:"club" jsonschema:"description=Club name as written in the text"`
	Kind     string `json:"kind" jsonschema:"enum=injury,enum=coach_change,enum=budget,enum=need,enum=departure"`
	Position string `json:"position" jsonschema:"enum=GK,enum=CB,enum=FB,enum=DM,enum=CM,enum=AM,enum=W,enum=ST,enum="`
	Summary  string `json:"summary" jsonschema:"description=One sentence, under 20 words"`
}

type extraction struct {
	Signals []ExtractedSignal `json:"signals"`
}

// ExtractSignals turns pasted news (articles, notes, tweets) into signals.
// knownClubs helps Claude normalise club names.
func (c *Client) ExtractSignals(ctx context.Context, text string, knownClubs []string) ([]ExtractedSignal, error) {
	prompt := fmt.Sprintf(`Extract football club signals relevant to a player agent from the news below: injuries, coaching changes, budget news, stated squad needs and player departures.
Use a club name from this list when it matches: %s.
Set position to the squad position the club now needs (GK, CB, FB, DM, CM, AM, W, ST), or "" if unclear.
Return an empty list if nothing relevant.

<news>
%s
</news>`, strings.Join(knownClubs, ", "), text)
	out, err := c.ask(ctx, prompt, anthropic.BetaOutputConfigEffortLow, &extraction{})
	if err != nil {
		return nil, err
	}
	var ex extraction
	if err := json.Unmarshal([]byte(out), &ex); err != nil {
		return nil, fmt.Errorf("parse signals: %w", err)
	}
	return ex.Signals, nil
}
