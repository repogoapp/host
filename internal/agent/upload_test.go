package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/apphome"
)

func TestSaveUploadsKeepsEveryFileAndItsName(t *testing.T) {
	t.Setenv(apphome.EnvVar, t.TempDir())
	in := []Upload{
		{Name: "IMG_4821.jpg", Data: []byte("one")},
		{Name: "img_4821.jpg", Data: []byte("two")},
		{Name: "IMG_4821 2.jpg", Data: []byte("three")},
		{Name: "photo (1).png", Data: []byte("four")},
	}
	want := []string{"IMG_4821.jpg", "img_4821 2.jpg", "IMG_4821 2 2.jpg", "photo 1.png"}
	first, err := SaveUploads(in)
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range first {
		data, err := os.ReadFile(a.Path)
		if err != nil || string(data) != string(in[i].Data) || a.Name != want[i] || filepath.Base(a.Path) != want[i] {
			t.Errorf("file %d = %q at %s holding %q (%v), want %q", i, a.Name, a.Path, data, err, want[i])
		}
	}
	// Another device sending the same name gets a folder of its own.
	second, err := SaveUploads(in[:1])
	if err != nil || second[0].Name != "IMG_4821.jpg" || second[0].Path == first[0].Path {
		t.Errorf("second message = %+v, %v", second, err)
	}
}
