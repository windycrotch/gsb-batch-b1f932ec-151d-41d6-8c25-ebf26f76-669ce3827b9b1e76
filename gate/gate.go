package main

import (
	"flag"
	"os"
	"os/signal"
	"runtime"
	"time"
	"utils"

	"gohappy/data"
	"gohappy/game/config"
	"gohappy/game/login"
	"gohappy/glog"

	jsoniter "github.com/json-iterator/go"
	ini "gopkg.in/ini.v1"
)

var (
	cfg *ini.File
	sec *ini.Section
	err error

	aesEnc *utils.AesEncrypt

	aesStatus bool

	node = flag.String("node", "", "If non-empty, start with this node")

	nodeName string

	json = jsoniter.ConfigCompatibleWithStandardLibrary

	//HeadImagList 默认头像
	HeadImagList []data.RegistPhoto
)

func main() {
	runtime.GOMAXPROCS(runtime.NumCPU())
	defer glog.Flush()
	//日志定义
	glog.Init()
	//加载配置
	cfg, err = ini.Load("conf.ini")
	if err != nil {
		panic(err)
	}
	cfg.BlockMode = false //只读
	//初始化
	aesInit()
	HeadImagList = data.RegistPhotos()
	//启动服务
	if *node == "" {
		panic("unknown node")
	}
	nodeName = cfg.Section("gate.node" + *node).Name()
	bind := cfg.Section(nodeName).Key("bind").Value()
	kind := cfg.Section(nodeName).Key("kind").Value()
	NewRemote(bind, kind)
	//配置初始化
	appid := cfg.Section("weixin").Key("appid").Value()
	appsecret := cfg.Section("weixin").Key("appsecret").Value()
	appkey := cfg.Section("weixin").Key("appkey").Value()
	mchid := cfg.Section("weixin").Key("mchid").Value()
	pattern := cfg.Section("weixin").Key("notifyPattern").Value()
	notifyURL := cfg.Section("weixin").Key("notifyUrl").Value()
	config.Init2Gate(appid, appsecret, appkey, mchid, pattern, notifyURL)
	//变量初始化
	secret := cfg.Section("gate").Key("secret").Value()
	login.TokenInit(secret)
	//wsServer
	addr := cfg.Section(nodeName).Key("addr").Value()
	wsServer := new(WSServer)
	wsServer.Addr = addr
	if wsServer != nil {
		wsServer.Start()
	}
	signalListen() //监听关闭信号
	//关停顺序：先关闭 websocket 监听（此后不再接受新连接）并断开全部
	//已连接客户端；WSServer.Close 会等待所有连接清理 goroutine 结束，
	//连接清理路径已同步完成 sessionHub.Detach 状态迁移。
	if wsServer != nil {
		wsServer.Close()
	}
	//通知 GateActor 执行有界关停：sessionHub.Shutdown 覆盖在线与离线
	//缓存全部角色，下发下线信号与唯一正式下线通知，并在约 2s 内收尾。
	Stop()
	//给本地 actor 邮箱中最后的下线/日志消息一个短暂冲刷窗口后退出；
	//端到端关停通常在数秒内完成，满足 15s 上限且可重复复现。
	<-time.After(500 * time.Millisecond)
}

func signalListen() {
	c := make(chan os.Signal)
	//signal.Notify(c)
	signal.Notify(c, os.Interrupt, os.Kill) //监听SIGINT和SIGKILL信号
	//signal.Stop(c)
	for {
		s := <-c
		glog.Error("get signal:", s)
		return
	}
}

// 加密初始化
func aesInit() {
	aesEnc = new(utils.AesEncrypt)
	key := cfg.Section("gate").Key("key").Value()
	aesEnc.SetKey([]byte(key))
	aesStatus = cfg.Section("login").Key("status").MustBool(false)
}

// 加密
func aesEn(doc []byte) (arrEncrypt []byte) {
	arrEncrypt, err = aesEnc.Encrypt(doc)
	if err != nil {
		glog.Errorf("arrEncrypt: %s", string(doc))
	}
	return
}

// 解密
func aesDe(arrEncrypt []byte) (bMsg []byte) {
	bMsg, err = aesEnc.Decrypt(arrEncrypt)
	if err != nil {
		glog.Errorf("arrEncrypt: %s", string(arrEncrypt))
	}
	return
}
