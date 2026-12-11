package controllers

import "gorm.io/gorm/clause"

// clauseForUpdate returns a SELECT ... FOR UPDATE locking clause.
//
// Every state-mutating project operation (approve, reject, mentor update)
// loads the target row with this clause inside a transaction. Concurrent
// operations on the same project then serialize on the row lock instead of
// interleaving, so the final state is always one explainable transition.
func clauseForUpdate() clause.Expression {
	return clause.Locking{Strength: "UPDATE"}
}
