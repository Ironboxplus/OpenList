package db

import (
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// A previously scraped "ignore" (Hidden=true) folder that later receives video
// works and is rescanned as a "collection" must become visible (Hidden=false).
func TestSaveScannedMediaItemUnhidesScrapedIgnoreUpgradedToCollection(t *testing.T) {
	rescanDB(t)
	now := time.Now()
	orig := &model.MediaItem{
		MediaType:   model.MediaTypeVideo,
		ScanPathID:  7,
		FolderPath:  "/lib",
		FileName:    "新上传合集",
		IsFolder:    true,
		ScrapedName: "新上传合集",
		VideoType:   model.VideoTypeIgnore,
		Hidden:      true,
		ScrapedAt:   &now,
		MediaCuration: model.MediaCuration{
			Source:          model.MediaSourceRule,
			Confidence:      0.85,
			IdentifyVersion: model.MediaIdentifyVersion,
		},
	}
	if err := db.Create(orig).Error; err != nil {
		t.Fatal(err)
	}

	rescanned := &model.MediaItem{
		MediaType:   model.MediaTypeVideo,
		ScanPathID:  7,
		FolderPath:  "/lib",
		FileName:    "新上传合集",
		IsFolder:    true,
		ScrapedName: "新上传合集",
		VideoType:   model.VideoTypeCollection,
		Hidden:      false,
		MediaCuration: model.MediaCuration{
			Source:          model.MediaSourceRule,
			Confidence:      0.8,
			IdentifyVersion: model.MediaIdentifyVersion,
		},
	}
	if err := SaveScannedMediaItem(rescanned, true); err != nil {
		t.Fatal(err)
	}
	got, err := GetMediaItemByID(orig.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.VideoType != model.VideoTypeCollection {
		t.Fatalf("VideoType = %q, want collection", got.VideoType)
	}
	if got.Hidden {
		t.Fatalf("Hidden remained true after scraped ignore folder was rescanned as collection")
	}
}

// TopLevel listing must hide children of visible folder works, while NOT hiding
// visible works sitting beneath a hidden/ignored parent folder.
func TestListMediaItemsTopLevelIgnoresHiddenParentFolder(t *testing.T) {
	rescanDB(t)
	hiddenParent := &model.MediaItem{
		MediaType: model.MediaTypeVideo, ScanPathID: 7,
		FolderPath: "/lib", FileName: "HiddenDir", IsFolder: true,
		VideoType: model.VideoTypeIgnore, Hidden: true,
	}
	if err := db.Create(hiddenParent).Error; err != nil {
		t.Fatal(err)
	}
	visibleChildUnderHidden := row(t, "/lib/HiddenDir", "MovieUnderHidden (2024)", model.VideoTypeMovie)
	visibleCol := row(t, "/lib", "VisibleCol", model.VideoTypeCollection)
	_ = row(t, "/lib/VisibleCol", "MovieInsideCol (2024)", model.VideoTypeMovie)

	f := false
	items, total, err := ListMediaItems(MediaItemQuery{
		MediaType: model.MediaTypeVideo,
		Hidden:    &f,
		TopLevel:  true,
		Page:      1,
		PageSize:  50,
	})
	if err != nil {
		t.Fatal(err)
	}
	found := map[uint]bool{}
	for _, it := range items {
		found[it.ID] = true
	}
	if !found[visibleCol.ID] {
		t.Fatalf("visible collection missing from TopLevel list (total=%d)", total)
	}
	if !found[visibleChildUnderHidden.ID] {
		t.Fatalf("visible movie under hidden parent was suppressed from TopLevel list (total=%d)", total)
	}
	if total != 2 {
		t.Fatalf("TopLevel total = %d, want 2 (VisibleCol + MovieUnderHidden)", total)
	}
}
