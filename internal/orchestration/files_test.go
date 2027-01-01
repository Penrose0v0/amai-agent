package orchestration

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"amai-agent/internal/execution/state/store"
)

func addFile(t *testing.T, a *Agent, s store.Session, name string, data []byte) store.File {
	t.Helper()
	f, err := a.AddFile(t.Context(), s.ID, name, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// drawing is w by h pixels, and its top left quarter is red.
func drawing(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{0, 0, 255, 255}
			if x < w/2 && y < h/2 {
				c = color.RGBA{255, 0, 0, 255}
			}
			img.Set(x, y, c)
		}
	}
	return img
}

func encoded(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestFilesGoWithThePromptAndStayInTheSession(t *testing.T) {
	a, f, s := setup(t)
	small := encoded(t, drawing(4, 2))
	picture, text := addFile(t, a, s, "shot 1.png", small), addFile(t, a, s, "../../notes.md", []byte("# Notes"))
	if picture.Type != "image/png" || picture.Size != int64(len(small)) || text.Name != ".._.._notes.md" {
		t.Fatalf("%+v %+v", picture, text)
	}
	files, err := a.files(t.Context(), s.ID, []string{picture.ID, text.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Turn(t.Context(), s.ID, "", TurnOptions{Files: files}); err != nil {
		t.Fatal(err)
	}
	_, path, err := a.File(t.Context(), s.ID, picture.ID)
	if err != nil || !strings.Contains(f.last(), "- "+path+" (image/png, ") || !strings.Contains(f.last(), "notes.md") {
		t.Errorf("%v, sent:\n%s", err, f.last())
	}
	if images := f.turns[0].Images; len(images) != 1 || images[0].MIME != "image/png" || !bytes.Equal(images[0].Data, small) {
		t.Errorf("%d images", len(images))
	}
	// The agent leaves something next to it, and the prompt is sent again.
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "copy.png"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if again, err := a.files(t.Context(), s.ID, []string{picture.ID}); err != nil || again[0] != picture {
		t.Errorf("%+v %v", again, err)
	}
	if s, _ = a.Store.Session(t.Context(), s.ID); s.Title != "shot 1.png" {
		t.Errorf("title %q", s.Title)
	}
	s, _ = a.SwitchBackend(t.Context(), s, "b", "")
	turn(t, a, s, "go on")
	if !strings.Contains(f.last(), "with files:\n- "+path) {
		t.Errorf("handed over:\n%s", f.last())
	}
	for _, id := range []string{"", "..", ".", "nope", picture.ID + "/../" + text.ID} {
		if _, _, err := a.File(t.Context(), s.ID, id); !errors.Is(err, ErrNoFile) {
			t.Errorf("%q: %v", id, err)
		}
	}
	if _, err := a.AddFile(t.Context(), s.ID, "x", io.MultiReader(strings.NewReader("x"), failing{})); err == nil {
		t.Error("half a file was kept")
	}
	if entries, err := os.ReadDir(a.Home.FilesDir(s.ID)); err != nil || len(entries) != 2 {
		t.Errorf("%v %v", entries, err)
	}
	if err := a.DeleteSession(t.Context(), s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.Home.FilesDir(s.ID)); !os.IsNotExist(err) {
		t.Errorf("the files are still there: %v", err)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("gone") }

func TestFileNames(t *testing.T) {
	for in, want := range map[string]string{
		"a/b\\c:d.txt":                      "a_b_c_d.txt",
		"截图 2027-01-01 3.14.15\u202fPM.png": "截图 2027-01-01 3.14.15 PM.png",
		"x\u202egnp.exe":                    "x_gnp.exe",
		"..":                                "file",
		" \n ":                              "file",
		strings.Repeat("长", 100) + ".pdf":   strings.Repeat("长", 65) + ".pdf",
	} {
		if got := fileName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestPicturesAreMadeFitForModels(t *testing.T) {
	dir := t.TempDir()
	prepare := func(name string, data []byte) (string, image.Image) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := picture(path)
		if !ok {
			return "", nil
		}
		img, _, err := image.Decode(bytes.NewReader(got.Data))
		if err != nil {
			t.Fatal(err)
		}
		return got.MIME, img
	}
	if kind, img := prepare("large.png", encoded(t, drawing(3000, 1500))); kind != "image/png" || img.Bounds().Dx() != 2000 || img.Bounds().Dy() != 1000 {
		t.Errorf("large: %s %v", kind, img.Bounds())
	}
	if kind, _ := prepare("text.png", []byte("no picture")); kind != "" {
		t.Errorf("text: %s", kind)
	}
	// Where the red quarter is once the picture is upright.
	var b bytes.Buffer
	if err := jpeg.Encode(&b, drawing(80, 40), nil); err != nil {
		t.Fatal(err)
	}
	for turned, want := range map[byte]string{1: "left top", 2: "right top", 3: "right bottom", 4: "left bottom", 5: "left top", 6: "right top", 7: "right bottom", 8: "left bottom"} {
		exif := append([]byte("\xff\xe1\x00\x22Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00"), turned, 0, 0, 0, 0, 0, 0, 0)
		_, img := prepare("photo.jpg", append(append([]byte("\xff\xd8"), exif...), b.Bytes()[2:]...))
		if img == nil {
			t.Fatalf("%d: no picture", turned)
		}
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		if (w < h) != (turned >= 5) {
			t.Errorf("%d: %d by %d", turned, w, h)
		}
		var got []string
		for where, at := range map[string]image.Point{"left top": {w / 4, h / 4}, "right top": {w * 3 / 4, h / 4}, "left bottom": {w / 4, h * 3 / 4}, "right bottom": {w * 3 / 4, h * 3 / 4}} {
			if r, _, b, _ := img.At(at.X, at.Y).RGBA(); r > b {
				got = append(got, where)
			}
		}
		if len(got) != 1 || got[0] != want {
			t.Errorf("%d: red is %v, want %s", turned, got, want)
		}
	}
}

func TestPicturesInAnswers(t *testing.T) {
	a, _, s := setup(t)
	workspace := a.Home.Expand(s.Workspace)
	outside := filepath.Join(a.Home.CredentialsDir(), "secret.png")
	temporary := filepath.Join(t.TempDir(), "chart.svg")
	for path, data := range map[string][]byte{
		filepath.Join(workspace, "a b.png"): encoded(t, drawing(1, 1)),
		filepath.Join(workspace, "x.txt"):   []byte("text"),
		outside:                             encoded(t, drawing(1, 1)),
		temporary:                           []byte("<svg/>"),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "link.png")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", filepath.Dir(temporary)) // the data of this test is in the usual one
	for path, want := range map[string]string{
		"a b.png": "image/png",
		"file://" + filepath.Join(workspace, "a b.png"): "image/png",
		temporary:       "image/svg+xml",
		"x.txt":         "",
		"link.png":      "",
		outside:         "",
		"../../etc/x":   "",
		"missing.png":   "",
		workspace:       "",
		"~/Desktop/x.p": "",
	} {
		if _, kind, err := a.Picture(s, path); kind != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q %v", path, kind, err)
		}
	}
}
