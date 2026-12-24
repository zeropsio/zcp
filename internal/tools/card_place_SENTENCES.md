# Where a card stands (`internal/ops/card_place.go`)

- CP-ONCE — Every tool whose answer Mate draws as a card ends its result with the same sentence: the agent never says where the card stands, Mate places it. Its `Test*` is in `card_place_test.go`; the pick of where a repository's code is kept is checked in `origin_test.go`. Breaks: the Mate says "the card above", and the card stands under it.
- CP-SECRET — A secret asked for an environment ends the same way (`internal/ops/card_place_test.go`). Breaks: the same words about a card the person fills with a key.
