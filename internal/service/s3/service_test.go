package s3_test

//go:generate go run go.uber.org/mock/mockgen@v0.6.0 -source=service.go -destination=mocks/mocks.go -package=mocks

import (
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"go.uber.org/mock/gomock"

	"cloud/internal/domain"
	"cloud/internal/service/s3"
	"cloud/internal/service/s3/mocks"
	"cloud/pkg/auth"
)

const (
	ownerID      = "111111111111111111111111"
	fileID       = "222222222222222222222222"
	otherOwnerID = "333333333333333333333333"
	testSecret   = "unit-test-signing-secret"
)

type fixture struct {
	repo    *mocks.MockRepository
	store   *mocks.MockObjectStore
	service *s3.Service
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	repo := mocks.NewMockRepository(ctrl)
	store := mocks.NewMockObjectStore(ctrl)
	service := s3.NewService(s3.Config{UserQuotaBytes: 100, MaxUploadBytes: 10}, repo, store,
		auth.New(testSecret, time.Hour), slog.New(slog.NewTextHandler(io.Discard, nil)))
	return fixture{repo: repo, store: store, service: service}
}

func sampleFile() *domain.File {
	return &domain.File{ID: fileID, OwnerID: ownerID, Name: "report.bin", Size: 5,
		ObjectKey: "users/" + ownerID + "/" + fileID, ContentType: "application/octet-stream"}
}

func requireError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func readDownload(t *testing.T, download *domain.Download) ([]byte, error) {
	t.Helper()
	if download == nil || download.Body == nil {
		t.Fatal("download has no body")
	}
	t.Cleanup(func() {
		if err := download.Body.Close(); err != nil {
			t.Errorf("close download: %v", err)
		}
	})
	return io.ReadAll(download.Body)
}
