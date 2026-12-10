// Command loadgen is a small load generator used by the acceptance checks.
// It creates a user, obtains N refresh tokens via logins, then fires a burst
// of concurrent refresh requests and reports latency percentiles.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/crypto/bcrypt"
)

type loginResp struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

func main() {
	base := flag.String("base", "http://127.0.0.1:18080", "proxy base URL")
	mongoURI := flag.String("mongo", "mongodb://127.0.0.1:27018", "mongo URI")
	dbName := flag.String("db", "jwt_auth_proxy_e2e_iso", "database")
	tokens := flag.Int("tokens", 20, "refresh tokens per user")
	conc := flag.Int("concurrency", 200, "concurrent requests")
	rounds := flag.Int("rounds", 3, "number of rounds")
	warm := flag.Bool("warm", true, "warm up the pool before timing")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(*mongoURI))
	if err != nil {
		panic(err)
	}
	db := client.Database(*dbName)

	runRound := func(label string) (*LoginSet, []float64, []int) {
		ls := mustLoginSet(db, *base, *tokens)
		lat := make([]float64, 0, *conc)
		codes := make([]int, 0, *conc)
		var mu sync.Mutex
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < *conc; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				tok := ls.tokens[i%len(ls.tokens)]
				body, _ := json.Marshal(map[string]string{"refreshToken": tok})
				req, _ := http.NewRequest("POST", *base+"/auth/refresh", bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+ls.access)
				req.Header.Set("Content-Type", "application/json")
				t0 := time.Now()
				resp, err := http.DefaultClient.Do(req)
				d := float64(time.Since(t0).Microseconds()) / 1000.0
				code := 0
				if err == nil {
					code = resp.StatusCode
					resp.Body.Close()
				}
				mu.Lock()
				lat = append(lat, d)
				codes = append(codes, code)
				mu.Unlock()
			}(i)
		}
		close(start)
		wg.Wait()
		return ls, lat, codes
	}

	if *warm {
		runRound("warmup")
	}
	var allPass = true
	for r := 0; r < *rounds; r++ {
		_, lat, codes := runRound(fmt.Sprintf("round-%d", r))
		sort.Float64s(lat)
		p := func(q float64) float64 {
			idx := int(float64(len(lat))*q) - 1
			if idx < 0 {
				idx = 0
			}
			return lat[idx]
		}
		ok, five := 0, 0
		for _, c := range codes {
			if c == 200 {
				ok++
			}
			if c >= 500 && c < 600 {
				five++
			}
		}
		p95, p99 := p(0.95), p(0.99)
		pass := p95 <= 250 && p99 <= 500 && five == 0
		if !pass {
			allPass = false
		}
		fmt.Printf("round %d: ok=%d 5xx=%d p95=%.0fms p99=%.0fms max=%.0fms PASS=%v\n",
			r, ok, five, p95, p99, lat[len(lat)-1], pass)
	}
	if !allPass {
		os.Exit(1)
	}
}

type LoginSet struct {
	access string
	tokens []string
}

func mustLoginSet(db *mongo.Database, base string, n int) *LoginSet {
	b := make([]byte, 6)
	rand.Read(b)
	email := "load_" + hex.EncodeToString(b) + "@example.com"
	pw, _ := bcrypt.GenerateFromPassword([]byte("12345678"), bcrypt.DefaultCost)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := db.Collection("users").InsertOne(ctx, bson.M{
		"email": email, "password": string(pw), "confirmed": true, "enabled": true,
		"otpEnabled": false, "otpSecret": "", "createDate": time.Now(),
	}); err != nil {
		panic(err)
	}
	ls := &LoginSet{}
	for i := 0; i < n; i++ {
		body, _ := json.Marshal(map[string]string{"email": email, "password": "12345678"})
		resp, err := http.Post(base+"/auth/login", "application/json", bytes.NewReader(body))
		if err != nil {
			panic(err)
		}
		var lr loginResp
		json.NewDecoder(resp.Body).Decode(&lr)
		resp.Body.Close()
		if lr.RefreshToken == "" {
			panic("login failed: " + email)
		}
		ls.access = lr.AccessToken
		ls.tokens = append(ls.tokens, lr.RefreshToken)
	}
	return ls
}
