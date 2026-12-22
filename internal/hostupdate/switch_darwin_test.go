package hostupdate

import (
	"testing"

	"github.com/repogoapp/host/internal/service"
)

func TestSwitchPreservesRollbackBinary(t *testing.T) {
	f := newFixture(t, "0.1.0", "0.2.0")
	lock, err := service.LockChanges(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := f.u.Update(t.Context(), false); err == nil {
		t.Fatal("swapped the CLI while switching")
	}
	if read(t, f.binary) != "old" {
		t.Fatal("lost the working CLI")
	}
}
