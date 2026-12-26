package usage

import (
	"regexp"
	"strings"
)

// PricesAsOf is the day the table below was copied from the public price pages
// of the providers. What it yields is a comparison, not a bill: subscriptions
// are not billed by token.
const PricesAsOf = "2026-12-26"

// price is in USD per million tokens. A model that is not listed has none, and
// its tokens are reported without an amount.
type price struct {
	in, read, write, writeLong, out float64
	// A prompt of the class over or larger (see contextClass) makes the whole
	// request cost long instead.
	over int
	long *price
	// fast multiplies every price in fast mode; 0 when none is published.
	fast float64
}

// Claude: cache writes for 5 minutes cost 1.25 times the input, for an hour 2 times.
func claude(in, read, out, fast float64) price {
	return price{in: in, read: read, write: in * 1.25, writeLong: in * 2, out: out, fast: fast}
}

// GPT: prompts over 272K tokens double the input and take 1.5 times the output.
// Codex does not say how long it caches for; the shorter write is assumed.
func gpt(in, read, out float64) price {
	p := price{in: in, read: read, write: in * 1.25, writeLong: in * 2.5, out: out, over: 272}
	p.long = &price{in: in * 2, read: read * 2, write: in * 2.5, writeLong: in * 5, out: out * 1.5}
	return p
}

func grok(in, read, out float64) price {
	return price{in: in, read: read, write: in, writeLong: in, out: out, over: 200,
		long: &price{in: in * 2, read: read * 2, write: in * 2, writeLong: in * 2, out: out * 2}}
}

func flat(in, read, out float64) price {
	return price{in: in, read: read, write: in, writeLong: in, out: out}
}

func haiku55() price {
	p, long := claude(0.1, 0.01, 0.5, 0), claude(0.5, 0.05, 2.5, 0)
	p.over, p.long = 100, &long
	return p
}

var prices = map[string]price{
	// platform.claude.com/docs/en/about-claude/pricing
	"claude-fable-5-2":  claude(8, 0.2, 40, 2),
	"claude-mythos-5-2": claude(8, 0.2, 40, 2),
	"claude-fable-5-1":  claude(10, 0.25, 50, 0),
	"claude-mythos-5-1": claude(10, 0.25, 50, 0),
	"claude-fable-5":    claude(10, 1, 50, 0),
	"claude-mythos-5":   claude(10, 1, 50, 0),
	"claude-opus-5-6":   claude(4, 0.2, 20, 2),
	"claude-opus-5-5":   claude(4, 0.2, 20, 2),
	"claude-opus-5":     claude(5, 0.5, 25, 2),
	"claude-opus-4-8":   claude(5, 0.5, 25, 0),
	"claude-opus-4-7":   claude(5, 0.5, 25, 0),
	"claude-opus-4-6":   claude(5, 0.5, 25, 0),
	"claude-opus-4-5":   claude(5, 0.5, 25, 0),
	"claude-opus-4-1":   claude(15, 1.5, 75, 0),
	"claude-opus-4":     claude(15, 1.5, 75, 0),
	"claude-sonnet-5-6": claude(2, 0.1, 10, 0),
	"claude-sonnet-5-5": claude(2, 0.1, 10, 0),
	"claude-sonnet-5":   claude(2, 0.2, 10, 0),
	"claude-sonnet-4-6": claude(3, 0.3, 15, 0),
	"claude-sonnet-4-5": claude(3, 0.3, 15, 0),
	"claude-sonnet-4":   claude(3, 0.3, 15, 0),
	"claude-haiku-5-5":  haiku55(),
	"claude-haiku-4-5":  claude(1, 0.1, 5, 0),

	// developers.openai.com/api/docs/pricing
	"gpt-6.3-astra": gpt(8, 0.4, 40),
	"gpt-6.2-astra": gpt(8, 0.4, 40),
	"gpt-6-astra":   gpt(10, 1, 50),
	"gpt-6.2-sol":   gpt(2, 0.1, 10),
	"gpt-6.1-sol":   gpt(2, 0.1, 10),
	"gpt-6-sol":     gpt(2, 0.2, 10),
	"gpt-6.1-terra": gpt(1, 0.05, 5),
	"gpt-6-luna":    gpt(0.1, 0.01, 0.5),
	"gpt-5.6-sol":   gpt(5, 0.5, 30),
	"gpt-5.6-terra": gpt(2, 0.2, 12),
	"gpt-5.6-luna":  gpt(0.2, 0.02, 1.2),
	"gpt-5.5":       gpt(5, 0.5, 30),
	"gpt-5.4":       gpt(2.5, 0.25, 15),
	"gpt-5.4-mini":  flat(0.75, 0.075, 4.5),
	"gpt-5.4-nano":  flat(0.2, 0.02, 1.25),
	"gpt-5.3-codex": flat(1.75, 0.175, 14),
	"gpt-5.2":       flat(1.75, 0.175, 14),
	"gpt-5.1":       flat(1.25, 0.125, 10),

	// docs.grok.com/docs/models. The "-build" models of Grok CLI are not listed.
	"grok-4.7": grok(2, 0.5, 6),
	"grok-4.6": grok(2, 0.5, 6),
	"grok-4.5": grok(2, 0.3, 6),
	"grok-4.3": grok(1.25, 0.2, 2.5),
}

// contextClass sorts prompts by the sizes at which some model gets dearer. It
// is stored with the tokens, so a price added later also fits older ones.
func contextClass(prompt int64) int {
	switch {
	case prompt > 272_000:
		return 272
	case prompt >= 200_000:
		return 200
	case prompt > 100_000:
		return 100
	}
	return 0
}

var (
	dated     = regexp.MustCompile(`[-@](20\d{2}-?\d{2}-?\d{2})$`)
	revisions = regexp.MustCompile(`-v\d+(:\d+)?$`)
)

// modelName is the provider's own name of a model. Gateways and cloud
// platforms put a route in front and a revision behind, and some write
// claude-opus-5.6 for claude-opus-5-6.
func modelName(raw string) string {
	m := strings.ToLower(strings.TrimSpace(raw))
	m = m[strings.LastIndexByte(m, '/')+1:]
	if i := strings.IndexByte(m, '['); i > 0 {
		m = m[:i]
	}
	if i := strings.Index(m, "claude-"); i >= 0 {
		m = strings.ReplaceAll(revisions.ReplaceAllString(m[i:], ""), ".", "-")
	}
	return dated.ReplaceAllString(m, "")
}

// cost converts tokens to USD, or reports that there is no price for them.
func cost(model string, ctx int, fast bool, t Tokens) (float64, bool) {
	p, ok := prices[model]
	if !ok || fast && p.fast == 0 {
		return 0, false
	}
	times := 1.0
	if fast {
		times = p.fast
	}
	if p.long != nil && ctx >= p.over {
		p = *p.long
	}
	return times / 1e6 * (float64(t.Input)*p.in + float64(t.CacheRead)*p.read + float64(t.CacheWrite)*p.write +
		float64(t.CacheWriteLong)*p.writeLong + float64(t.Output)*p.out), true
}
