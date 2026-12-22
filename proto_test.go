package main

import (
	"context"
	"testing"

	"github.com/brotherlogic/devcontainer-manager/proto"
	"github.com/brotherlogic/devcontainer-manager/server"
	goproto "google.golang.org/protobuf/proto"
)

func TestProtoTypesExist(t *testing.T) {
	// Try to instantiate proto messages to verify they are compiled and available
	var req proto.ListContainersRequest
	var resp proto.ListContainersResponse
	var container proto.Container
	var status proto.ContainerStatus = proto.ContainerStatus_RUNNING

	t.Logf("Proto types loaded successfully: req=%T, resp=%T, container=%T, status=%v", &req, &resp, &container, status)
}

func TestManagerProtoTypesExist(t *testing.T) {
	var upReq proto.UpRequest
	var upResp proto.UpResponse
	var downReq proto.DownRequest
	var downResp proto.DownResponse
	var listReq proto.ListRequest
	var listResp proto.ListResponse
	var state proto.State = proto.State_DCM_RECEIVED
	var config proto.DevcontainerConfig
	var identifier proto.Identifier

	t.Logf("Manager proto types loaded: %T %T %T %T %T %T %v %T %T",
		&upReq, &upResp, &downReq, &downResp, &listReq, &listResp, state, &config, &identifier)
}

func TestPushPromptProtoTypesExist(t *testing.T) {
	var upReq proto.UpRequest
	upReq.Model = "gemini-2.5-pro"

	var pushReq proto.PushPromptRequest
	var pushResp proto.PushPromptResponse

	t.Logf("PushPrompt proto types: upReq.Model=%s, pushReq=%T, pushResp=%T", upReq.Model, &pushReq, &pushResp)
}

func TestProtoDevcontainerConfigIsEurorackListRPC(t *testing.T) {
	cache := server.NewCache()
	srv := server.NewServer(cache, nil)

	cache.Update("eurorack-1280", &proto.DevcontainerConfig{
		Id:         "eurorack-1280",
		State:      proto.State_DCM_READY,
		IsEurorack: true,
	})
	cache.Update("standard-1281", &proto.DevcontainerConfig{
		Id:         "standard-1281",
		State:      proto.State_DCM_READY,
		IsEurorack: false,
	})

	resp, err := srv.List(context.Background(), &proto.ListRequest{})
	if err != nil {
		t.Fatalf("unexpected error from List RPC: %v", err)
	}
	if len(resp.GetConfigs()) != 2 {
		t.Fatalf("expected 2 configs from List RPC, got %d", len(resp.GetConfigs()))
	}

	wireBytes, err := goproto.Marshal(resp)
	if err != nil {
		t.Fatalf("goproto.Marshal failed: %v", err)
	}
	var wireResp proto.ListResponse
	if err := goproto.Unmarshal(wireBytes, &wireResp); err != nil {
		t.Fatalf("goproto.Unmarshal failed: %v", err)
	}

	got := make(map[string]bool, len(wireResp.GetConfigs()))
	for _, cfg := range wireResp.GetConfigs() {
		got[cfg.GetId()] = cfg.GetIsEurorack()
	}

	if val, ok := got["eurorack-1280"]; !ok || !val {
		t.Errorf("expected eurorack-1280 IsEurorack = true in List RPC wire response, got ok=%v val=%v", ok, val)
	}
	if val, ok := got["standard-1281"]; !ok || val {
		t.Errorf("expected standard-1281 IsEurorack = false in List RPC wire response, got ok=%v val=%v", ok, val)
	}
}
