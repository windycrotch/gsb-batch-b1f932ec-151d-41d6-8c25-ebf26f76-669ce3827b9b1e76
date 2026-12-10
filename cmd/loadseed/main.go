// Command loadseed 为本地压测/并发验证幂等创建固定的应用与账号。
//
// 固定 ID 使得压测脚本无需动态发现 app_id；重复执行不会产生重复数据：
//
//	go run ./cmd/loadseed -config config/config.yaml
//
// 输出一行 JSON：{"app_id":"...","username":"loaduser","password":"Load@12345"}
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"

	"lauth/internal/boot"
	"lauth/internal/model"
	"lauth/pkg/database"
)

// 与 scripts/load_test.py、scripts/concurrency_check.py 的默认值保持一致。
const (
	seedAppID      = "11111111-1111-4111-8111-111111111111"
	seedAppName    = "loadtest-app"
	seedAppKey     = "loadtest-app-key"
	seedAppSecret  = "loadtest-app-secret"
	seedUserID     = "22222222-2222-4222-8222-222222222222"
	seedUsername   = "loaduser"
	seedPassword   = "Load@12345"
	seedUserNick   = "Load Test User"
)

func main() {
	configPath := flag.String("config", "config/config.yaml", "path to config yaml")
	flag.Parse()

	cfg, err := boot.InitConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	db, err := database.NewPostgresDB(&cfg.Database)
	if err != nil {
		log.Fatalf("connect postgres: %v", err)
	}

	// 确保本命令依赖的表存在（正常流程下服务启动时已 AutoMigrate 全量表）。
	if err := db.AutoMigrate(&model.App{}, &model.User{}); err != nil {
		log.Fatalf("auto migrate: %v", err)
	}

	// 幂等创建固定应用。
	var app model.App
	err = db.Where("id = ?", seedAppID).First(&app).Error
	if err != nil {
		app = model.App{
			ID:        seedAppID,
			Name:      seedAppName,
			AppKey:    seedAppKey,
			AppSecret: seedAppSecret,
			Status:    model.AppStatusEnabled,
		}
		if err := db.Create(&app).Error; err != nil {
			// 并发/重复执行时可能命中 name 唯一索引，回退为按名称查询。
			if err2 := db.Where("name = ?", seedAppName).First(&app).Error; err2 != nil {
				log.Fatalf("create seed app: %v", err)
			}
		}
	} else {
		if app.Status != model.AppStatusEnabled {
			db.Model(&app).Update("status", model.AppStatusEnabled)
		}
	}

	// 幂等创建固定账号（明文密码由 User.BeforeCreate 钩子 bcrypt 哈希）。
	var user model.User
	err = db.Where("id = ?", seedUserID).First(&user).Error
	if err != nil {
		user = model.User{
			ID:       seedUserID,
			AppID:    seedAppID,
			Username: seedUsername,
			Password: seedPassword,
			Nickname: seedUserNick,
			Name:     seedUserNick,
			Status:   model.UserStatusEnabled,
		}
		if err := db.Create(&user).Error; err != nil {
			log.Fatalf("create seed user: %v", err)
		}
	} else {
		if user.Status != model.UserStatusEnabled {
			if err := db.Model(&user).Update("status", model.UserStatusEnabled).Error; err != nil {
				log.Fatalf("enable seed user: %v", err)
			}
		}
		// 确保归属应用与用户名正确（历史脏数据修正）。
		if user.AppID != seedAppID || user.Username != seedUsername {
			db.Model(&user).Updates(map[string]interface{}{
				"app_id":   seedAppID,
				"username": seedUsername,
			})
		}
	}

	out := map[string]string{
		"app_id":   seedAppID,
		"username": seedUsername,
		"password": seedPassword,
		"user_id":  seedUserID,
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	log.Printf("seed ready: app=%s user=%s", seedAppID, seedUsername)
}
