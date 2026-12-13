package snowflake_test

import (
	"errors"
	"github.com/Martindeeepdark/go-common/snowflake"
	"github.com/sony/sonyflake"
	"testing"
)

func TestExplicitMachineID(t *testing.T) {
	err := snowflake.InitDefault(snowflake.WithMachineID(func() (uint16, error) { return 3421, nil }))
	if err != nil {
		t.Fatal(err)
	}
	id := snowflake.NewID()
	if sonyflake.MachineID(uint64(id)) != 3421 {
		t.Fatalf("explicit machine ID ignored: %d", id)
	}
	if id == snowflake.NewID() {
		t.Fatal("duplicate IDs")
	}
}

func TestMachineIDError(t *testing.T) {
	cause := errors.New("machine id unavailable")
	_, err := snowflake.New(snowflake.WithMachineID(func() (uint16, error) { return 0, cause }))
	if !errors.Is(err, cause) {
		t.Fatalf("unexpected error %v", err)
	}
}
