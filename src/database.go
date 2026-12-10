package main

import (
	"context"
	"log"
	"os"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type Database struct {
	Client   *mongo.Client
	Database *mongo.Database
}

var _databaseInstance *Database
var _databaseOnce sync.Once

func GetDatatabase() *Database {
	_databaseOnce.Do(func() {
		_databaseInstance = &Database{}
	})
	return _databaseInstance
}

func (db *Database) connectMongoDb(url, dbName string) {
	log.Println("Connecting to MongoDB at", url, "...")
	clientOptions := options.Client().ApplyURI(url).
		// Allow enough concurrent operations to sustain bursty refresh traffic
		// (200 concurrent requests) without queueing on the connection pool.
		SetMaxPoolSize(200).
		SetMinPoolSize(10).
		SetMaxConnIdleTime(5 * time.Minute)
	client, err := mongo.Connect(context.TODO(), clientOptions)
	if err != nil {
		log.Fatal(err)
		os.Exit(-1)
	}
	err = client.Ping(context.TODO(), nil)
	if err != nil {
		log.Fatal(err)
		os.Exit(-1)
	}
	db.Client = client
	db.Database = client.Database(dbName)
	db.warmUpPool()
	log.Println("Connected to MongoDB!")
}

// warmUpPool opens a batch of connections up front so that a burst of
// concurrent requests does not pay the cost of establishing 200 new
// connections at the same moment (which is slow and can trip per-operation
// timeouts on loaded hosts).
func (db *Database) warmUpPool() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const parallelism = 64
	sem := make(chan struct{}, parallelism)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			_ = db.Database.Collection("_warmup").FindOne(ctx, bson.M{"_id": "warmup"}).Err()
		}()
	}
	wg.Wait()
}

func (db *Database) disconnect() {
	log.Println("Closing MongoDB connection...")
	db.Client.Disconnect(context.TODO())
	log.Println("Closed MongoDB connection!")
}

func (db *Database) GetObjectID(id string) primitive.ObjectID {
	objID, _ := primitive.ObjectIDFromHex(id)
	return objID
}

func (db *Database) GetIDFilter(id string) primitive.M {
	objID := db.GetObjectID(id)
	return bson.M{"_id": objID}
}
