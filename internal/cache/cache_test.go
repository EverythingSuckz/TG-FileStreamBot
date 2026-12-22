package cache

import (
	"reflect"
	"testing"

	"EverythingSuckz/fsb/internal/types"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

func TestCachedFileCanBeRead(t *testing.T) {
	InitCache(zap.NewNop())
	for _, location := range []tg.InputFileLocationClass{
		&tg.InputDocumentFileLocation{ID: 1, AccessHash: 2, FileReference: []byte{3}},
		&tg.InputPhotoFileLocation{ID: 1, AccessHash: 2, FileReference: []byte{3}, ThumbSize: "y"},
	} {
		want := types.File{Location: location, FileSize: 5, FileName: "a.mp4", MimeType: "video/mp4", ID: 1}
		if err := GetCache().Set("key", &want, 60); err != nil {
			t.Fatal(err)
		}
		var got types.File
		if err := GetCache().Get("key", &got); err != nil {
			t.Errorf("%T: %v", location, err)
		} else if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
}
