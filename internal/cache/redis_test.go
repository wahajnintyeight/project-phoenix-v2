package cache

import (
	"context"
	"net"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestInitialConnectionFailureKeepsClientAndRecovers(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	t.Setenv("DISABLE_REDIS", "false")
	t.Setenv("REDIS_HOST", "127.0.0.1")
	t.Setenv("REDIS_PORT", strconv.Itoa(port))
	t.Setenv("REDIS_USER", "")
	t.Setenv("REDIS_PASSWORD", "")
	previous := redisObj
	redisObj = &Redis{}
	t.Cleanup(func() {
		if redisObj.client != nil {
			redisObj.client.Close()
		}
		redisObj = previous
	})

	instance := GetInstance()
	client, ok := instance.GetClient().(*redis.Client)
	if !ok || client == nil {
		t.Fatal("initial connection failure must leave a usable client")
	}
	if _, err := instance.Get("missing"); err == nil {
		t.Fatal("expected an error while Redis is unavailable")
	}

	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Log("redis-server unavailable; skipping recovery portion")
		return
	}
	server := exec.Command(binary, "--bind", "127.0.0.1", "--port", strconv.Itoa(port), "--save", "", "--appendonly", "no")
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		err = client.Ping(ctx).Err()
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("client did not recover after Redis started: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if GetInstance() != instance {
		t.Fatal("expected the same Redis instance after recovery")
	}
}
