package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	guuid "github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// RefreshToken is a long-lived token used to obtain new access tokens. A token
// may be consumed exactly once; consumed tokens are marked and rejected on any
// further use.
type RefreshToken struct {
	ID         primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserID     primitive.ObjectID `json:"userId" bson:"userId"`
	Token      string             `json:"token" bson:"token"`
	CreateDate time.Time          `json:"createDate" bson:"createDate"`
	ExpiryDate time.Time          `json:"expiryDate" bson:"expiryDate"`
	Used       bool               `json:"used" bson:"used"`
	UsedDate   *time.Time         `json:"usedDate,omitempty" bson:"usedDate,omitempty"`
	// SessionEpoch is the user's session epoch at issuance time. If the user's
	// epoch has advanced (logout/disable/delete), this token is invalid.
	SessionEpoch int64 `json:"-" bson:"sessionEpoch"`
}

type RefreshTokenRepository struct {
}

var _refreshTokenRepositoryInstance *RefreshTokenRepository
var _refreshTokenRepositoryOnce sync.Once

func GetRefreshTokenRepository() *RefreshTokenRepository {
	_refreshTokenRepositoryOnce.Do(func() {
		_refreshTokenRepositoryInstance = &RefreshTokenRepository{}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Create unique index on 'token'
		mod := mongo.IndexModel{
			Keys: bson.M{
				"token": 1,
			},
			Options: options.Index().SetUnique(true),
		}
		_, err := _refreshTokenRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
		// Create index on 'userId' for fast invalidation of all tokens of one user
		mod = mongo.IndexModel{
			Keys: bson.M{
				"userId": 1,
			},
			Options: options.Index().SetUnique(false),
		}
		_, err = _refreshTokenRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
		// Create index on 'expiryDate' for cleanup
		mod = mongo.IndexModel{
			Keys: bson.M{
				"expiryDate": 1,
			},
			Options: options.Index().SetUnique(false),
		}
		_, err = _refreshTokenRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
	})
	return _refreshTokenRepositoryInstance
}

func (r *RefreshTokenRepository) GetCollection() *mongo.Collection {
	return GetDatatabase().Database.Collection("refresh_tokens")
}

// Create inserts the given refresh token. It returns an error instead of
// silently swallowing database failures so callers never report success for a
// token that has not actually been persisted.
func (r *RefreshTokenRepository) Create(u *RefreshToken) error {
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

// CreateNew generates, persists and returns a brand new refresh token for the
// given user. It retries in the unlikely event of a random token collision.
func (r *RefreshTokenRepository) CreateNew(user *User) (*RefreshToken, error) {
	var lastErr error
	for i := 0; i < 5; i++ {
		now := time.Now()
		e := &RefreshToken{
			Token:        guuid.New().String(),
			CreateDate:   now,
			ExpiryDate:   now.Add(time.Duration(time.Minute) * GetConfig().RefreshTokenLifetime),
			UserID:       user.ID,
			Used:         false,
			SessionEpoch: user.SessionEpoch,
		}
		if err := r.Create(e); err != nil {
			lastErr = err
			if mongo.IsDuplicateKeyError(err) {
				continue
			}
			return nil, err
		}
		return e, nil
	}
	if lastErr == nil {
		lastErr = errors.New("could not generate a unique refresh token")
	}
	return nil, lastErr
}

// ConsumeToken atomically marks a still-valid, not-yet-used refresh token as
// used and returns it. It returns (nil, nil) if the token does not exist, has
// expired or has already been consumed. Because the check and the update happen
// in a single atomic database operation, concurrent callers presenting the same
// token can never both succeed.
//
// When ownerID is non-empty, the token is only consumed if it belongs to that
// user. Putting the ownership check into the same atomic filter means an
// attacker cannot burn another user's token by presenting it with their own
// access token.
func (r *RefreshTokenRepository) ConsumeToken(token, ownerID string) (*RefreshToken, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := time.Now()
	filter := bson.M{
		"token":      token,
		"used":       bson.M{"$ne": true},
		"expiryDate": bson.M{"$gt": now},
	}
	if ownerID != "" {
		filter["userId"] = GetDatatabase().GetObjectID(ownerID)
	}
	update := bson.M{
		"$set": bson.M{
			"used":     true,
			"usedDate": now,
		},
	}
	var refreshToken RefreshToken
	err := r.GetCollection().FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&refreshToken)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, err
	}
	return &refreshToken, nil
}

func (r *RefreshTokenRepository) GetOne(id string) *RefreshToken {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var refreshToken RefreshToken
	err := r.GetCollection().FindOne(ctx, GetDatatabase().GetIDFilter(id)).Decode(&refreshToken)
	if err != nil {
		return nil
	}
	if refreshToken.ExpiryDate.Before(time.Now()) {
		r.Delete(&refreshToken)
		return nil
	}
	return &refreshToken
}

func (r *RefreshTokenRepository) GetByToken(token string) *RefreshToken {
	rt := r.GetAnyByToken(token)
	if rt == nil {
		return nil
	}
	if rt.ExpiryDate.Before(time.Now()) {
		r.Delete(rt)
		return nil
	}
	return rt
}

// GetAnyByToken returns the token document regardless of its expiry or usage
// state. This is used by logout so that a token which has just been rotated
// (and therefore marked as used) can still identify the owning user whose other
// tokens must be invalidated.
func (r *RefreshTokenRepository) GetAnyByToken(token string) *RefreshToken {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var refreshToken RefreshToken
	err := r.GetCollection().FindOne(ctx, bson.M{"token": token}).Decode(&refreshToken)
	if err != nil {
		return nil
	}
	return &refreshToken
}

// DeleteStaleForUser removes every refresh token of the given user whose session
// epoch is lower than the provided epoch. Tokens minted after an epoch bump
// (e.g. by a login that occurred after a logout) carry the current epoch and are
// preserved. Legacy tokens without an epoch field match (BSON null sorts below
// any number), so they are removed as intended.
func (r *RefreshTokenRepository) DeleteStaleForUser(userID string, epoch int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := r.GetCollection().DeleteMany(ctx, bson.M{
		"userId":       GetDatatabase().GetObjectID(userID),
		"sessionEpoch": bson.M{"$lt": epoch},
	})
	if err != nil {
		log.Println("Could not delete stale refresh tokens for user", userID, ":", err)
	}
	return err
}

// DeleteAllForUser removes every refresh token (valid, expired or used) of the
// given user. This is the invalidation primitive used by account deletion.
func (r *RefreshTokenRepository) DeleteAllForUser(userID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := r.GetCollection().DeleteMany(ctx, bson.M{"userId": GetDatatabase().GetObjectID(userID)})
	if err != nil {
		log.Println("Could not delete refresh tokens for user", userID, ":", err)
	}
	return err
}

func (r *RefreshTokenRepository) Delete(u *RefreshToken) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := r.GetCollection().DeleteOne(ctx, bson.M{"_id": u.ID})
	if err != nil {
		log.Println(err)
	}
}

// FindUnusedToken returns a fresh token value not currently present in the
// collection. It is retained for tests; application code uses CreateNew, which
// generates and inserts atomically.
func (r *RefreshTokenRepository) FindUnusedToken() string {
	var token string = ""
	for i := 1; i <= 20 && token == ""; i++ {
		token = guuid.New().String()
		if r.GetAnyByToken(token) != nil {
			token = ""
		}
	}
	return token
}

func (r *RefreshTokenRepository) CleanUp() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := r.GetCollection().DeleteMany(ctx, bson.M{"expiryDate": bson.M{"$lte": time.Now()}})
	if err != nil {
		log.Println(err)
	}
}
