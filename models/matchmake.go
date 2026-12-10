package models

import "time"

type MatchmakingRequest struct {
	NodeFields
	Queue string
	User  User
	Rank  int
	Delta int
}

func (MatchmakingRequest) IsNode() {}

// MatchPair is the two requests a matchmaking round decided to pair.
type MatchPair struct {
	A MatchmakingRequest
	B MatchmakingRequest
}

// MatchmakeOutcome is the durable record of a user's most recent successful
// pairing. It is the replayable counterpart of the ephemeral "matched"
// pub/sub event: when a client (re)subscribes, the most recent outcome is
// delivered first so a missed notification never becomes a permanent wait.
type MatchmakeOutcome struct {
	NodeFields
	User User
	Game Game
}

// MatchmakeClaim marks a user as currently belonging to a game in the
// NEGOTIATION state. Enforced one-per-user by the database primary key.
type MatchmakeClaim struct {
	User      User
	GameId    string
	CreatedAt time.Time
}
