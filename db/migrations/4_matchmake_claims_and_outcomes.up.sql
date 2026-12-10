-- A claim is held for exactly as long as a user belongs to a game in the
-- NEGOTIATION state. The primary key on user_id makes it impossible for a
-- single user to be placed into more than one negotiating game at the same
-- time, even across concurrent matchmakers or a crash/restart cycle: any
-- competing pairing transaction that tries to insert a second claim for the
-- same user fails and rolls back atomically.
CREATE TABLE matchmake_claims (
    user_id integer PRIMARY KEY REFERENCES users(id),
    game_id integer NOT NULL REFERENCES games(id),
    created_at timestamp without time zone NOT NULL
);

-- Durable record of the most recent pairing result for each user. Unlike
-- pg_notify, which is fire-and-forget and only delivered to connections that
-- happen to be LISTENing at commit time, rows in this table survive crashes
-- and allow a freshly (re-)subscribed client to recover the "matched" event
-- it may have missed instead of waiting forever.
CREATE TABLE matchmake_outcomes (
    id bigserial PRIMARY KEY,
    user_id integer NOT NULL REFERENCES users(id),
    game_id integer NOT NULL REFERENCES games(id),
    created_at timestamp without time zone NOT NULL
);

CREATE UNIQUE INDEX matchmake_outcomes_user_idx ON matchmake_outcomes (user_id);
