package web

import (
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
)

func TestDownloadTaskStoreTracksLifecycle(t *testing.T) {
	store := NewDownloadTaskStore()
	task := store.Create("esjzone", "1755960125", DownloadTaskOptions{
		Title:    "queued title",
		CoverURL: "https://example.com/queued-cover.jpg",
	})

	store.MarkRunning(task.ID, "esjzone", "1755960125", "example title", 12)
	store.MarkProgress(task.ID, 3, 12, "chapter 3")
	store.MarkExporting(task.ID, 12, 12)

	exporting, ok := store.Snapshot(task.ID)
	if !ok {
		t.Fatalf("expected task snapshot in exporting phase")
	}
	if exporting.Phase != "exporting" {
		t.Fatalf("expected exporting phase, got %s", exporting.Phase)
	}
	if exporting.CompletedChapters >= exporting.TotalChapters {
		t.Fatalf("expected progress to stay below 100%% while exporting, got %d/%d", exporting.CompletedChapters, exporting.TotalChapters)
	}

	store.MarkCompleted(task.ID, "example title", "https://example.com/final-cover.jpg", []string{"a.epub"})

	snapshot, ok := store.Snapshot(task.ID)
	if !ok {
		t.Fatalf("expected task snapshot")
	}
	if snapshot.Status != "completed" {
		t.Fatalf("expected completed status, got %s", snapshot.Status)
	}
	if snapshot.Phase != "completed" {
		t.Fatalf("expected completed phase, got %s", snapshot.Phase)
	}
	if snapshot.Title != "example title" {
		t.Fatalf("expected title to be tracked, got %s", snapshot.Title)
	}
	if snapshot.CoverURL != "https://example.com/final-cover.jpg" {
		t.Fatalf("expected cover URL to be tracked, got %s", snapshot.CoverURL)
	}
	if snapshot.CompletedChapters != snapshot.TotalChapters {
		t.Fatalf("expected completed progress after finish, got %d/%d", snapshot.CompletedChapters, snapshot.TotalChapters)
	}
	if snapshot.TotalChapters < 12 {
		t.Fatalf("expected total chapters to include downloaded work, got %d", snapshot.TotalChapters)
	}
	if len(snapshot.Exported) != 1 || snapshot.Exported[0] != "a.epub" {
		t.Fatalf("expected exported file, got %+v", snapshot.Exported)
	}
	if len(snapshot.Messages) < 4 {
		t.Fatalf("expected lifecycle messages, got %+v", snapshot.Messages)
	}
	foundEPUBElapsed := false
	for _, msg := range snapshot.Messages {
		if strings.Contains(msg.Text, "总耗时（下载+导出）") {
			foundEPUBElapsed = true
			break
		}
	}
	if !foundEPUBElapsed {
		t.Fatalf("expected epub elapsed-time message, got %+v", snapshot.Messages)
	}
}

func TestDownloadTaskStoreTracksFailure(t *testing.T) {
	store := NewDownloadTaskStore()
	task := store.Create("esjzone", "1755960125")

	store.MarkFailed(task.ID, errors.New("download failed"))

	snapshot, ok := store.Snapshot(task.ID)
	if !ok {
		t.Fatalf("expected task snapshot")
	}
	if snapshot.Status != "failed" {
		t.Fatalf("expected failed status, got %s", snapshot.Status)
	}
	if snapshot.Error != "download failed" {
		t.Fatalf("expected failure message, got %s", snapshot.Error)
	}
	if snapshot.FinishedAt == nil {
		t.Fatalf("expected failure timestamp")
	}
}

func TestDownloadTaskStoreKeepsLocalSavingChapterTotal(t *testing.T) {
	store := NewDownloadTaskStore()
	task := store.Create("ciweimao", "100445947", DownloadTaskOptions{Target: DownloadTaskTargetLocal})

	store.MarkRunning(task.ID, "ciweimao", "100445947", "example title", 444)
	store.MarkProgress(task.ID, 444, 444, "last chapter")
	store.MarkExporting(task.ID, 444, 444)

	saving, ok := store.Snapshot(task.ID)
	if !ok {
		t.Fatalf("expected task snapshot in saving phase")
	}
	if saving.Phase != "saving" {
		t.Fatalf("expected saving phase, got %s", saving.Phase)
	}
	if saving.CompletedChapters != 444 || saving.TotalChapters != 444 {
		t.Fatalf("expected local save progress to stay at chapter count, got %d/%d", saving.CompletedChapters, saving.TotalChapters)
	}

	store.MarkCompleted(task.ID, "example title", "", nil)
	completed, ok := store.Snapshot(task.ID)
	if !ok {
		t.Fatalf("expected completed task snapshot")
	}
	if completed.CompletedChapters != 444 || completed.TotalChapters != 444 {
		t.Fatalf("expected local completed progress to stay at chapter count, got %d/%d", completed.CompletedChapters, completed.TotalChapters)
	}
}

func TestDownloadTaskSnapshotSanitizesNonFiniteSpeed(t *testing.T) {
	store := NewDownloadTaskStore()
	task := store.Create("esjzone", "1755960125")

	store.update(task.ID, func(item *DownloadTask) {
		item.Speed = math.Inf(1)
		item.ETA = "123秒"
	})

	snapshot, ok := store.Snapshot(task.ID)
	if !ok {
		t.Fatalf("expected task snapshot")
	}
	if snapshot.Speed != 0 {
		t.Fatalf("expected speed to be sanitized to 0, got %v", snapshot.Speed)
	}
	if snapshot.ETA != "" {
		t.Fatalf("expected eta to be cleared when speed is invalid, got %q", snapshot.ETA)
	}
}

func TestConcurrentTaskSnapshot(t *testing.T) {
	store := NewDownloadTaskStore()
	task := store.Create("site", "book")
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 1; i <= 200; i++ {
			store.MarkProgress(task.ID, i, 200, "chapter")
		}
	})
	for range 200 {
		got, ok := store.Snapshot(task.ID)
		if !ok || got.ID != task.ID {
			t.Fatal("missing task")
		}
		if len(got.Messages) > 0 {
			got.Messages[0].Text = "edited"
		}
	}
	wg.Wait()
	got, _ := store.Snapshot(task.ID)
	if got.CompletedChapters != 200 || got.Messages[0].Text == "edited" {
		t.Fatal("invalid snapshot")
	}
}
