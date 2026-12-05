package markov

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/ikawaha/kagome-dict/dict"
	"github.com/ikawaha/kagome-dict/ipa"
	kagometokenizer "github.com/ikawaha/kagome/v2/tokenizer"
)

// Token represents a single morphological token used by the Markov chain.
type Token struct {
	Surface string
	Class   string
}

// Tokenizer splits plain text into BOS/EOS-delimited token sequences.
type Tokenizer interface {
	Tokenize(text string) []Token
}

// KagomeTokenizer uses kagome with the IPA dictionary and an optional user dictionary
// (e.g. stamps.txt from traQRoboLuke).
type KagomeTokenizer struct {
	t *kagometokenizer.Tokenizer
}

// NewKagomeTokenizer initializes a kagome IPA tokenizer, loading userDictPath if present.
func NewKagomeTokenizer(userDictPath string) (*KagomeTokenizer, error) {
	var userDict *dict.UserDict
	userDictPath = strings.TrimSpace(userDictPath)
	if userDictPath != "" {
		ud, err := dict.NewUserDict(userDictPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("create user dictionary %q: %w", userDictPath, err)
			}
			log.Printf("traq/markov: user dictionary %q not found; continuing without it", userDictPath)
			userDict = &dict.UserDict{}
		} else {
			userDict = ud
		}
	} else {
		userDict = &dict.UserDict{}
	}

	t, err := kagometokenizer.New(ipa.Dict(), kagometokenizer.UserDict(userDict))
	if err != nil {
		return nil, fmt.Errorf("create kagome tokenizer: %w", err)
	}
	return &KagomeTokenizer{t: t}, nil
}

// Tokenize applies traQRoboLuke's pre/post filters and returns BOS/EOS-framed tokens.
func (kt *KagomeTokenizer) Tokenize(text string) []Token {
	text = preRemoveCitation(text)
	rawTokens := kt.t.Tokenize(text)

	tokens := make([]Token, len(rawTokens))
	for i, tok := range rawTokens {
		surface := tok.Surface
		class := "DUMMY_CLASS"
		if tok.ID == kagometokenizer.BosEosID {
			class = "BOS_EOS"
			surface = fmt.Sprintf("<%s>", tok.Surface)
		}
		if len(tok.Features()) != 0 {
			class = tok.Features()[0]
		}
		tokens[i] = Token{
			Surface: surface,
			Class:   class,
		}
	}

	tokens = postRemoveCodeBlocks(tokens)
	tokens = postEndInLink(tokens)
	tokens = postRemoveBlank(tokens)
	return tokens
}

func preRemoveCitation(text string) string {
	text = strings.ReplaceAll(text, "[引用メッセージ]", "")
	text = strings.ReplaceAll(text, "[添付ファイル]", "")
	return text
}

func postRemoveCodeBlocks(tokens []Token) []Token {
	filtered := make([]Token, 0, len(tokens))
	inCodeBlock := false
	for _, tok := range tokens {
		if len(tok.Surface) >= 3 && tok.Surface[:3] == "```" {
			inCodeBlock = !inCodeBlock
			continue
		}
		if !inCodeBlock {
			filtered = append(filtered, tok)
		}
	}
	return filtered
}

func postEndInLink(tokens []Token) []Token {
	out := make([]Token, 0, len(tokens))
	for _, tok := range tokens {
		if len(tok.Surface) > 4 && tok.Surface[:4] == "http" {
			break
		}
		out = append(out, tok)
	}
	return out
}

func postRemoveBlank(tokens []Token) []Token {
	res := make([]Token, 0, len(tokens))
	for _, tok := range tokens {
		if !isBlank(tok.Surface) {
			res = append(res, tok)
		}
	}
	return res
}

func isBlank(text string) bool {
	if text == "" {
		return true
	}
	for _, c := range text {
		if c != ' ' && c != '\n' && c != '\t' && c != '\r' {
			return false
		}
	}
	return true
}
