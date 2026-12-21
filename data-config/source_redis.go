package cherryDataConfig

import (
	"context"
	"fmt"

	cerr "github.com/cherry-game/cherry/error"
	clog "github.com/cherry-game/cherry/logger"
	cprofile "github.com/cherry-game/cherry/profile"
	"github.com/go-redis/redis/v8"
)

type (
	// SourceRedis loads data config from Redis.
	//
	// Reads data_config properties from profile-x.json; when "data_source" is
	// "redis", Redis is used to read data config files. A Redis subscription
	// notifies which config changed and triggers a reload. After startup it
	// subscribes to "subscribeKey" and loads on change.
	SourceRedis struct {
		redisConfig
		changeFn ConfigChangeFn
		close    chan bool
		rdb      *redis.Client
	}

	redisConfig struct {
		Address      string `json:"address"`       // redis address
		Password     string `json:"password"`      // password
		DB           int    `json:"db"`            // db index
		PrefixKey    string `json:"prefix_key"`    // key prefix
		SubscribeKey string `json:"subscribe_key"` // subscribe key
	}
)

func (r *SourceRedis) Name() string {
	return "redis"
}

func (r *SourceRedis) Init(_ IDataConfig) {
	// Read data_config->redis node
	dataConfig := cprofile.GetConfig("data_config").GetConfig(r.Name())
	if dataConfig.Unmarshal(&r.redisConfig) != nil {
		clog.Warnf("[data_config]->[%s] node in `%s` file not found.", r.Name(), cprofile.Name())
		return
	}

	r.newRedis()
	r.close = make(chan bool)

	go r.newSubscribe()
}

func (r *SourceRedis) newRedis() {
	r.rdb = redis.NewClient(&redis.Options{
		Addr:     r.Address,
		Password: r.Password,
		DB:       r.DB,
		OnConnect: func(ctx context.Context, cn *redis.Conn) error {
			clog.Infof("data config for redis connected")
			return nil
		},
	})
}

func (r *SourceRedis) newSubscribe() {
	if r.SubscribeKey == "" {
		panic("subscribe key is empty.")
	}

	sub := r.rdb.Subscribe(context.Background(), r.SubscribeKey)

	defer func(sub *redis.PubSub) {
		err := sub.Close()
		if err != nil {
			clog.Warn(err)
		}
	}(sub)

	for {
		select {
		case <-r.close:
			return
		case ch := <-sub.Channel():
			if ch.Payload == "" {
				continue
			}

			clog.Infof("[name = %s] trigger file change.", ch.Payload)

			data, err := r.ReadBytes(ch.Payload)
			if err != nil {
				clog.Warnf("[name = %s] read data error = %s", ch.Payload, err)
				continue
			}

			if r.changeFn != nil {
				r.changeFn(ch.Payload, data)
			}
		}
	}
}

func (r *SourceRedis) ReadBytes(configName string) ([]byte, error) {
	if configName == "" {
		return nil, cerr.Errorf("configName is empty. [prefixKey = %s]", r.PrefixKey)
	}

	key := fmt.Sprintf("%s:%s", r.PrefixKey, configName)

	return r.rdb.Get(context.Background(), key).Bytes()
}

func (r *SourceRedis) OnChange(fn ConfigChangeFn) {
	r.changeFn = fn
}

func (r *SourceRedis) Stop() {
	clog.Infof("close redis client [address = %s]", r.Address)
	r.close <- true

	if r.rdb != nil {
		err := r.rdb.Close()
		if err != nil {
			clog.Error(err)
		}
	}
}
