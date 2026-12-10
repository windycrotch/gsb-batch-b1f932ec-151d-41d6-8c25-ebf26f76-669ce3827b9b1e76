package main

import (
	"context"
	"log"
	"sync"
	"time"

	guuid "github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const PendingActionTypeConfirmAccount = 1
const PendingActionTypeChangeEmail = 2
const PendingActionTypeInitPasswordReset = 3

type PendingAction struct {
	ID         primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserID     primitive.ObjectID `json:"userId" bson:"userId"`
	Token      string             `json:"token" bson:"token"`
	ActionType int                `json:"actionType" bson:"actionType"`
	Payload    string             `json:"payload" bson:"payload"`
	CreateDate time.Time          `json:"createDate" bson:"createDate"`
	ExpiryDate time.Time          `json:"expiryDate" bson:"expiryDate"`
}

type PendingActionRepository struct {
}

var _pendingActionRepositoryInstance *PendingActionRepository
var _pendingActionRepositoryOnce sync.Once

func GetPendingActionRepository() *PendingActionRepository {
	_pendingActionRepositoryOnce.Do(func() {
		_pendingActionRepositoryInstance = &PendingActionRepository{}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Create unique index on 'token'
		mod := mongo.IndexModel{
			Keys: bson.M{
				"token": 1,
			},
			Options: options.Index().SetUnique(true),
		}
		_, err := _pendingActionRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
		// Create non-unique index on 'payload'
		col := &options.Collation{
			Strength: 1,
			Locale:   "en",
		}
		mod = mongo.IndexModel{
			Keys: bson.M{
				"payload": 1,
			},
			Options: options.Index().SetUnique(false).SetCollation(col),
		}
		_, err = _pendingActionRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
		// Create non-unique index on 'userId' for fast invalidation of all
		// pending actions of one user
		mod = mongo.IndexModel{
			Keys: bson.M{
				"userId": 1,
			},
			Options: options.Index().SetUnique(false),
		}
		_, err = _pendingActionRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
		// Create non-unique index on 'expiryDate' for cleanup
		mod = mongo.IndexModel{
			Keys: bson.M{
				"expiryDate": 1,
			},
			Options: options.Index().SetUnique(false),
		}
		_, err = _pendingActionRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
	})
	return _pendingActionRepositoryInstance
}

func (r *PendingActionRepository) GetCollection() *mongo.Collection {
	return GetDatatabase().Database.Collection("pending_actions")
}

func (r *PendingActionRepository) Create(u *PendingAction) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := r.GetCollection().InsertOne(ctx, u)
	if err != nil {
		return err
	}
	if oid, ok := res.InsertedID.(primitive.ObjectID); ok {
		u.ID = oid
	}
	return nil
}

func (r *PendingActionRepository) GetOne(id string) *PendingAction {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pendingAction PendingAction
	err := r.GetCollection().FindOne(ctx, GetDatatabase().GetIDFilter(id)).Decode(&pendingAction)
	if err != nil {
		return nil
	}
	if pendingAction.ExpiryDate.Before(time.Now()) {
		r.Delete(&pendingAction)
		return nil
	}
	return &pendingAction
}

func (r *PendingActionRepository) GetByToken(token string) *PendingAction {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pendingAction PendingAction
	err := r.GetCollection().FindOne(ctx, bson.M{"token": token}).Decode(&pendingAction)
	if err != nil {
		return nil
	}
	if pendingAction.ExpiryDate.Before(time.Now()) {
		r.Delete(&pendingAction)
		return nil
	}
	return &pendingAction
}

func (r *PendingActionRepository) GetByPayload(payload string) []*PendingAction {
	var results []*PendingAction
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	col := &options.Collation{
		Strength: 1,
		Locale:   "en",
	}
	cur, err := r.GetCollection().Find(ctx, bson.M{
		"payload":    payload,
		"expiryDate": bson.M{"$gte": time.Now()},
	}, options.Find().SetCollation(col))
	if err != nil {
		return results
	}
	for cur.Next(ctx) {
		var pendingAction PendingAction
		err := cur.Decode(&pendingAction)
		if err != nil {
			return results
		}
		results = append(results, &pendingAction)
	}
	cur.Close(ctx)
	return results
}

func (r *PendingActionRepository) Delete(u *PendingAction) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := r.GetCollection().DeleteOne(ctx, bson.M{"_id": u.ID})
	if err != nil {
		log.Println(err)
	}
}

// DeleteAllForUser removes every pending action (signup confirmation, e-mail
// change confirmation, password reset confirmation) of the given user. It is
// invoked when an account is deleted so that previously mailed links stop
// working.
func (r *PendingActionRepository) DeleteAllForUser(userID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := r.GetCollection().DeleteMany(ctx, bson.M{"userId": GetDatatabase().GetObjectID(userID)})
	if err != nil {
		log.Println("Could not delete pending actions for user", userID, ":", err)
	}
	return err
}

func (r *PendingActionRepository) FindUnusedToken() string {
	var token string = ""
	for i := 1; i <= 20 && token == ""; i++ {
		token = guuid.New().String()
		if r.GetByToken(token) != nil {
			token = ""
		}
	}
	return token
}

func (r *PendingActionRepository) CleanUp() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := r.GetCollection().DeleteMany(ctx, bson.M{"expiryDate": bson.M{"$lte": time.Now()}})
	if err != nil {
		log.Println(err)
	}
}
