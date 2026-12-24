package ops

import (
	"strings"
	"testing"
)

// witness: internal/ops/secret_ask.go | ask.Environment.Name, read) + CardPlace → ask.Environment.Name, read)
func TestSecretAsk_CPSecret_LeavesTheCardsPlaceToMate(t *testing.T) {
	t.Parallel()
	if words := secretAskWords(SecretAsk{}); !strings.HasSuffix(words, CardPlace) {
		t.Errorf("a secret's ask ends %q", words)
	}
}
