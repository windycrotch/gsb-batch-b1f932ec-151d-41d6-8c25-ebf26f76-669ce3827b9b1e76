package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/crypto/bcrypt"
)

type User struct {
	ID             primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	Email          string             `json:"email" bson:"email"`
	HashedPassword string             `json:"password,omitempty" bson:"password"`
	Confirmed      bool               `json:"confirmed" bson:"confirmed"`
	Enabled        bool               `json:"enabled" bson:"enabled"`
	OTPEnabled     bool               `json:"otpEnabled" bson:"otpEnabled"`
	OTPSecret      string             `bson:"otpSecret"`
	CreateDate     time.Time          `json:"createDate" bson:"createDate"`
	Data           interface{}        `json:"data" bson:"data,omitempty"`
	// SessionEpoch fences credential issuance. It is incremented atomically
	// whenever all sessions of the user are invalidated (logout, disable,
	// delete). A refresh token carries the epoch at which it was issued; a
	// token whose epoch no longer matches the user's current epoch is refused
	// even if a concurrent delete of the token document was missed.
	SessionEpoch int64 `json:"-" bson:"sessionEpoch"`
}

type UserRepository struct {
}

var _userRepositoryInstance *UserRepository
var _userRepositoryOnce sync.Once

func GetUserRepository() *UserRepository {
	_userRepositoryOnce.Do(func() {
		_userRepositoryInstance = &UserRepository{}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Create unique index on 'email'
		col := &options.Collation{
			Strength: 1,
			Locale:   "en",
		}
		mod := mongo.IndexModel{
			Keys: bson.M{
				"email": 1,
			},
			Options: options.Index().SetUnique(true).SetCollation(col),
		}
		_, err := _userRepositoryInstance.GetCollection().Indexes().CreateOne(ctx, mod)
		if err != nil {
			log.Fatal(err)
		}
	})
	return _userRepositoryInstance
}

func (r *UserRepository) GetCollection() *mongo.Collection {
	return GetDatatabase().Database.Collection("users")
}

func (r *UserRepository) Create(u *User) error {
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

func (r *UserRepository) GetOne(id string) *User {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var user User
	err := r.GetCollection().FindOne(ctx, GetDatatabase().GetIDFilter(id)).Decode(&user)
	if err != nil {
		return nil
	}
	return &user
}

func (r *UserRepository) GetByEmail(email string) *User {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var user User
	col := &options.Collation{
		Strength: 1,
		Locale:   "en",
	}
	err := r.GetCollection().FindOne(ctx, bson.M{"email": email}, options.FindOne().SetCollation(col)).Decode(&user)
	if err != nil {
		return nil
	}
	return &user
}

// Update persists the mutable profile fields of a user (email address, hashed
// password, OTP configuration and custom data). Account state fields
// (enabled/confirmed) are deliberately not written here so that a stale copy of
// a user object can never silently revert a concurrent disable/confirmation.
// Use SetEnabled/SetConfirmed for those.
func (r *UserRepository) Update(u *User) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := r.GetCollection().UpdateOne(ctx, bson.M{"_id": u.ID}, bson.M{"$set": bson.M{
		"email":      u.Email,
		"password":   u.HashedPassword,
		"otpEnabled": u.OTPEnabled,
		"otpSecret":  u.OTPSecret,
		"data":       u.Data,
	}})
	if err != nil {
		log.Println("Could not update user", u.ID.Hex(), ":", err)
	}
	return err
}

// BumpSessionEpoch atomically increments the session epoch of a user and
// returns the new value. It is the fence used by logout/disable/delete. Users
// created before the epoch fence was introduced have no sessionEpoch field
// (treated as 0); their first invalidation moves them to 1, so tokens minted
// with the legacy 0 value can never match again.
func (r *UserRepository) BumpSessionEpoch(id primitive.ObjectID) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var res struct {
		SessionEpoch int64 `bson:"sessionEpoch"`
	}
	err := r.GetCollection().FindOneAndUpdate(ctx,
		bson.M{"_id": id},
		bson.M{"$inc": bson.M{"sessionEpoch": 1}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&res)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return 0, nil
		}
		log.Println("Could not bump session epoch for user", id.Hex(), ":", err)
		return 0, err
	}
	return res.SessionEpoch, nil
}

// SetEnabled atomically updates the enabled flag of a user.
func (r *UserRepository) SetEnabled(id primitive.ObjectID, enabled bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := r.GetCollection().UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"enabled": enabled}})
	if err != nil {
		log.Println("Could not set enabled state for user", id.Hex(), ":", err)
	}
	return err
}

// DisableUser atomically disables a user and bumps the session epoch in a
// single database operation. This is the commit point that invalidates every
// previously issued refresh token: a token minted under the old epoch can no
// longer be exchanged for an access token. It returns the new epoch.
func (r *UserRepository) DisableUser(id primitive.ObjectID) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var res struct {
		SessionEpoch int64 `bson:"sessionEpoch"`
	}
	err := r.GetCollection().FindOneAndUpdate(ctx,
		bson.M{"_id": id},
		bson.M{"$set": bson.M{"enabled": false}, "$inc": bson.M{"sessionEpoch": 1}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&res)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return 0, nil
		}
		log.Println("Could not disable user", id.Hex(), ":", err)
		return 0, err
	}
	return res.SessionEpoch, nil
}

// SetConfirmed atomically updates the confirmed flag of a user.
func (r *UserRepository) SetConfirmed(id primitive.ObjectID, confirmed bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := r.GetCollection().UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"confirmed": confirmed}})
	if err != nil {
		log.Println("Could not set confirmed state for user", id.Hex(), ":", err)
	}
	return err
}

// Delete removes the user and every credential/confirmation artifact belonging
// to it: all refresh tokens and all pending actions (signup confirmation,
// e-mail change confirmation, password reset confirmation). The user document
// is removed first so that concurrent requests which already hold references to
// the user fail their subsequent lookups; the dependent records are removed
// afterwards so no usable token or confirmation link is left behind.
//
// The whole operation runs under the per-user lock, making it linearizable with
// respect to concurrent token refreshes, logins and logouts.
func (r *UserRepository) Delete(u *User) error {
	lock := GetUserLock(u.ID.Hex())
	lock.Lock()
	defer lock.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var firstErr error
	if _, err := r.GetCollection().DeleteOne(ctx, bson.M{"_id": u.ID}); err != nil {
		log.Println("Could not delete user", u.ID.Hex(), ":", err)
		firstErr = err
	}
	if err := GetRefreshTokenRepository().DeleteAllForUser(u.ID.Hex()); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := GetPendingActionRepository().DeleteAllForUser(u.ID.Hex()); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (r *UserRepository) GetHashedPassword(password string) string {
	pwHash, _ := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(pwHash)
}

func (r *UserRepository) CheckPassword(hashedPassword, password string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password))
	return err == nil
}
