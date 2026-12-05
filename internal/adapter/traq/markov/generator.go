package markov

import (
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"
)

// Generator implements an N-gram Markov chain text generator compatible with traQRoboLuke.
type Generator struct {
	GramN     int
	corpus    []string
	corpusInv map[string]int
	chain     map[string][]int
	rng       *rand.Rand
	mtx       sync.Mutex
}

// NewGenerator constructs a thread-safe Markov Generator with order gramN.
func NewGenerator(gramN int) (*Generator, error) {
	if gramN <= 0 {
		return nil, fmt.Errorf("gram size must be positive: %d", gramN)
	}
	return &Generator{
		GramN:     gramN,
		corpus:    []string{},
		corpusInv: make(map[string]int),
		chain:     make(map[string][]int),
		rng:       rand.New(rand.NewSource(time.Now().UnixNano())),
	}, nil
}

func (g *Generator) getTokenIDLocked(token string) int {
	if id, exists := g.corpusInv[token]; exists {
		return id
	}
	id := len(g.corpus)
	g.corpus = append(g.corpus, token)
	g.corpusInv[token] = id
	return id
}

// AddSequences adds one or more tokenized utterances to the Markov transition table.
func (g *Generator) AddSequences(sequences ...[]Token) {
	g.mtx.Lock()
	defer g.mtx.Unlock()

	for _, seq := range sequences {
		if len(seq) < 2 {
			continue
		}
		ids := make([]int, len(seq))
		for i, tok := range seq {
			ids[i] = g.getTokenIDLocked(tok.Surface)
		}
		for i := 1; i < len(ids); i++ {
			key := fmt.Sprint(ids[max(0, i-g.GramN):i])
			g.chain[key] = append(g.chain[key], ids[i])
		}
	}
}

// Generate samples a text sequence from <BOS> to <EOS> up to maxLength tokens.
func (g *Generator) Generate(maxLength int) (string, error) {
	if maxLength < 2 {
		return "", fmt.Errorf("maximum length must be at least 2: %d", maxLength)
	}

	g.mtx.Lock()
	defer g.mtx.Unlock()

	bosID := g.getTokenIDLocked("<BOS>")
	eosID := g.getTokenIDLocked("<EOS>")
	result := []int{bosID}

	for len(result) < maxLength {
		key := fmt.Sprint(result[max(0, len(result)-g.GramN):])
		candidates := g.chain[key]
		if len(candidates) == 0 {
			return "", fmt.Errorf("no Markov transition for state %s", key)
		}
		nextTokenID := candidates[g.rng.Intn(len(candidates))]
		result = append(result, nextTokenID)
		if nextTokenID == eosID {
			var buf strings.Builder
			for _, id := range result {
				if id == bosID || id == eosID {
					continue
				}
				buf.WriteString(g.corpus[id])
			}
			return buf.String(), nil
		}
	}

	return "", fmt.Errorf("generated sequence did not reach EOS within %d tokens", maxLength)
}
