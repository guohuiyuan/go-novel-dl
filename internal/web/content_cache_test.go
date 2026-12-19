package web

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

func TestCacheWaiterCanCancelAndOwnerSurvivesReset(t *testing.T) {
	s := &Service{}
	c := &s.contentCache().chapters
	key := contentKey{book: "1"}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		c.load(context.Background(), key, time.Minute, func() (model.Chapter, error) {
			close(started)
			<-release
			return model.Chapter{ID: "old"}, nil
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := c.load(ctx, key, time.Minute, func() (model.Chapter, error) { t.Fatal("duplicate request"); return model.Chapter{}, nil })
	s.resetContentCache()
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("owner blocked")
	}
	got, err := s.contentCache().chapters.load(context.Background(), key, time.Minute, func() (model.Chapter, error) { return model.Chapter{ID: "new"}, nil })
	if err != nil || got.ID != "new" {
		t.Fatal(got, err)
	}
}
