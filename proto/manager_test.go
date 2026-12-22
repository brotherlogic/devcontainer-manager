package proto_test

import (
	"testing"

	pb "github.com/brotherlogic/devcontainer-manager/proto"
	goproto "google.golang.org/protobuf/proto"
)

func TestHarnessEnumAndField(t *testing.T) {
	if pb.Harness_HARNESS_UNSPECIFIED != 0 {
		t.Errorf("expected HARNESS_UNSPECIFIED = 0, got %d", pb.Harness_HARNESS_UNSPECIFIED)
	}
	if pb.Harness_HARNESS_ANTIGRAVITY != 1 {
		t.Errorf("expected HARNESS_ANTIGRAVITY = 1, got %d", pb.Harness_HARNESS_ANTIGRAVITY)
	}
	if pb.Harness_HARNESS_PI != 2 {
		t.Errorf("expected HARNESS_PI = 2, got %d", pb.Harness_HARNESS_PI)
	}

	req := &pb.UpRequest{
		Harness: pb.Harness_HARNESS_PI,
	}

	if req.GetHarness() != pb.Harness_HARNESS_PI {
		t.Errorf("expected req.GetHarness() = HARNESS_PI, got %v", req.GetHarness())
	}
}

func TestDevcontainerConfigIsEurorack(t *testing.T) {
	defaultCfg := &pb.DevcontainerConfig{Id: "standard-1"}
	if defaultCfg.GetIsEurorack() {
		t.Errorf("expected default GetIsEurorack() = false, got true")
	}

	eurorackCfg := &pb.DevcontainerConfig{
		Id:         "eurorack-1280",
		State:      pb.State_DCM_READY,
		IsEurorack: true,
	}
	if !eurorackCfg.GetIsEurorack() {
		t.Errorf("expected eurorackCfg.GetIsEurorack() = true, got false")
	}

	fieldDesc := eurorackCfg.ProtoReflect().Descriptor().Fields().ByNumber(8)
	if fieldDesc == nil {
		t.Fatalf("expected field number 8 to exist on DevcontainerConfig descriptor")
	}
	if string(fieldDesc.Name()) != "is_eurorack" {
		t.Errorf("expected field 8 name to be %q, got %q", "is_eurorack", fieldDesc.Name())
	}

	for _, tc := range []struct {
		name string
		cfg  *pb.DevcontainerConfig
		want bool
	}{
		{name: "true", cfg: eurorackCfg, want: true},
		{name: "false", cfg: defaultCfg, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := goproto.Marshal(tc.cfg)
			if err != nil {
				t.Fatalf("goproto.Marshal failed: %v", err)
			}
			var decoded pb.DevcontainerConfig
			if err := goproto.Unmarshal(data, &decoded); err != nil {
				t.Fatalf("goproto.Unmarshal failed: %v", err)
			}
			if decoded.GetId() != tc.cfg.GetId() {
				t.Errorf("expected Id %q, got %q", tc.cfg.GetId(), decoded.GetId())
			}
			if decoded.GetIsEurorack() != tc.want {
				t.Errorf("expected IsEurorack %v, got %v", tc.want, decoded.GetIsEurorack())
			}
		})
	}

	listResp := &pb.ListResponse{
		Configs: []*pb.DevcontainerConfig{eurorackCfg, defaultCfg},
	}
	data, err := goproto.Marshal(listResp)
	if err != nil {
		t.Fatalf("goproto.Marshal(ListResponse) failed: %v", err)
	}
	var decodedList pb.ListResponse
	if err := goproto.Unmarshal(data, &decodedList); err != nil {
		t.Fatalf("goproto.Unmarshal(ListResponse) failed: %v", err)
	}
	if len(decodedList.GetConfigs()) != 2 {
		t.Fatalf("expected 2 configs in decoded ListResponse, got %d", len(decodedList.GetConfigs()))
	}
	gotByID := make(map[string]bool, len(decodedList.GetConfigs()))
	for _, cfg := range decodedList.GetConfigs() {
		gotByID[cfg.GetId()] = cfg.GetIsEurorack()
	}
	if !gotByID["eurorack-1280"] {
		t.Errorf("expected eurorack-1280 IsEurorack = true in decoded ListResponse")
	}
	if val, ok := gotByID["standard-1"]; !ok || val {
		t.Errorf("expected standard-1 IsEurorack = false in decoded ListResponse, got ok=%v val=%v", ok, val)
	}
}
