package s3_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"go.uber.org/mock/gomock"

	"cloud/internal/domain"
	"cloud/internal/service/s3"
)

func TestUploadQuotaBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name        string
		quota, used int64
		size        int
		wantError   error
	}{
		{"exact remaining quota", 10, 6, 4, nil},
		{"above remaining quota", 10, 6, 5, domain.ErrQuotaExceeded},
		{"exact file limit", 100, 0, 10, nil},
		{"above file limit", 100, 0, 11, domain.ErrQuotaExceeded},
		{"full quota", 10, 10, 1, domain.ErrQuotaExceeded},
		{"already above quota", 10, 11, 1, domain.ErrQuotaExceeded},
		{"zero quota", 0, 0, 0, domain.ErrQuotaExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: tc.quota, UsedBytes: tc.used}, nil)
			payload := bytes.Repeat([]byte{0xff}, tc.size)
			var objectKey string
			if tc.used < tc.quota {
				put := f.store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, key, _ string, body io.Reader) error {
						objectKey = key
						got, err := io.ReadAll(body)
						if !bytes.Equal(got, payload) {
							t.Errorf("stored bytes = %x, want %x", got, payload)
						}
						return err
					})
				if tc.wantError == nil {
					reserve := f.repo.EXPECT().ReserveSpace(gomock.Any(), ownerID, int64(tc.size)).Return(nil).After(put)
					f.repo.EXPECT().CreateFile(gomock.Any(), gomock.Cond(func(file *domain.File) bool {
						return file != nil && file.OwnerID == ownerID && file.Size == int64(tc.size) && file.ObjectKey == objectKey
					})).Return(nil).After(reserve)
				} else {
					f.store.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key string) error {
						if key != objectKey {
							t.Errorf("cleanup key = %q, want %q", key, objectKey)
						}
						return nil
					}).After(put)
				}
			}
			file, err := f.service.Upload(t.Context(), ownerID, domain.Upload{Name: "binary.bin", Body: bytes.NewReader(payload)})
			requireError(t, err, tc.wantError)
			if tc.wantError != nil {
				if file != nil {
					t.Fatal("failed upload returned a file")
				}
			} else if file == nil || file.Size != int64(tc.size) {
				t.Fatalf("upload returned file %v, want size %d", file, tc.size)
			}
		})
	}
}

func TestUploadRollback(t *testing.T) {
	storageErr := errors.New("storage write failed")
	metadataErr := errors.New("metadata write failed")
	for _, tc := range []struct {
		name                                        string
		putErr, reserveErr, metadataErr, releaseErr error
		cancelRequest                               bool
		want                                        error
	}{
		{name: "partial storage failure", putErr: storageErr, want: storageErr},
		{name: "quota consumed by another upload", reserveErr: domain.ErrQuotaExceeded, want: domain.ErrQuotaExceeded},
		{name: "metadata failure", metadataErr: metadataErr, want: metadataErr},
		{name: "canceled request still rolls back", metadataErr: metadataErr, cancelRequest: true, want: metadataErr},
		{name: "quota rollback failure still cleans storage", metadataErr: metadataErr, releaseErr: errors.New("quota storage unavailable"), want: metadataErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: 100}, nil)
			var key string
			last := f.store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, objectKey, _ string, body io.Reader) error {
					key = objectKey
					data, err := io.ReadAll(body)
					requireError(t, err, nil)
					if string(data) != "hello" {
						t.Fatalf("stored data = %q", data)
					}
					return tc.putErr
				})
			if tc.putErr == nil {
				last = f.repo.EXPECT().ReserveSpace(gomock.Any(), ownerID, int64(5)).Return(tc.reserveErr).After(last)
				if tc.reserveErr == nil {
					last = f.repo.EXPECT().CreateFile(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ *domain.File) error {
						if tc.cancelRequest {
							cancel()
						}
						return tc.metadataErr
					}).After(last)
					last = f.repo.EXPECT().ReleaseSpace(gomock.Any(), ownerID, int64(5)).DoAndReturn(func(ctx context.Context, _ string, _ int64) error {
						requireError(t, ctx.Err(), nil)
						return tc.releaseErr
					}).After(last)
				}
			}
			f.store.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, objectKey string) error {
				requireError(t, ctx.Err(), nil)
				if _, ok := ctx.Deadline(); !ok {
					t.Error("storage cleanup has no timeout")
				}
				if objectKey != key {
					t.Errorf("cleanup key = %q, want %q", objectKey, key)
				}
				return nil
			}).After(last)
			file, err := f.service.Upload(ctx, ownerID, domain.Upload{Name: "file.bin", Body: strings.NewReader("hello")})
			requireError(t, err, tc.want)
			if file != nil {
				t.Fatal("failed upload returned a file")
			}
		})
	}
}

func TestUploadReaderFailure(t *testing.T) {
	f := newFixture(t)
	want := errors.New("client stream interrupted")
	f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: 100}, nil)
	put := f.store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, body io.Reader) error { _, err := io.ReadAll(body); return err })
	f.store.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).After(put)
	body := io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(want))
	file, err := f.service.Upload(t.Context(), ownerID, domain.Upload{Name: "file.bin", Body: body})
	requireError(t, err, want)
	if file != nil {
		t.Fatal("interrupted upload returned a file")
	}
}

func TestUploadRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		body io.Reader
	}{
		{"", strings.NewReader("a")}, {"   ", strings.NewReader("a")},
		{"/", strings.NewReader("a")}, {".", strings.NewReader("a")},
		{"bad\nname", strings.NewReader("a")}, {"bad\x00name", strings.NewReader("a")},
		{string([]byte{0xff}), strings.NewReader("a")}, {strings.Repeat("a", 256), strings.NewReader("a")},
		{"valid.bin", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: 100}, nil)
			_, err := f.service.Upload(t.Context(), ownerID, domain.Upload{Name: tc.name, Body: tc.body})
			requireError(t, err, domain.ErrInvalidArgument)
		})
	}
}

func TestUploadNormalizesDisplayName(t *testing.T) {
	for _, name := range []string{"folder/report.bin", `C:\folder\report.bin`, "  report.bin  "} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: 100}, nil)
			f.store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ string, body io.Reader) error {
					_, err := io.Copy(io.Discard, body)
					return err
				})
			f.repo.EXPECT().ReserveSpace(gomock.Any(), ownerID, int64(1)).Return(nil)
			f.repo.EXPECT().CreateFile(gomock.Any(), gomock.Cond(func(file *domain.File) bool {
				return file != nil && file.Name == "report.bin"
			})).Return(nil)
			file, err := f.service.Upload(t.Context(), ownerID, domain.Upload{Name: name, Body: strings.NewReader("x")})
			requireError(t, err, nil)
			if file.Name != "report.bin" {
				t.Fatalf("display name = %q", file.Name)
			}
		})
	}
}

func TestConcurrentUploadsOnlyKeepReservedFile(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var readers, reservations atomic.Int32
	ready := make(chan struct{})
	f.repo.EXPECT().UserByID(gomock.Any(), ownerID).DoAndReturn(func(ctx context.Context, _ string) (*domain.User, error) {
		if readers.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
			return &domain.User{QuotaBytes: 10}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}).Times(2)
	f.store.EXPECT().Put(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, body io.Reader) error {
			_, err := io.Copy(io.Discard, body)
			return err
		}).Times(2)
	f.repo.EXPECT().ReserveSpace(gomock.Any(), ownerID, int64(6)).DoAndReturn(func(_ context.Context, _ string, _ int64) error {
		if reservations.Add(1) == 1 {
			return nil
		}
		return domain.ErrQuotaExceeded
	}).Times(2)
	f.repo.EXPECT().CreateFile(gomock.Any(), gomock.Cond(func(file *domain.File) bool {
		return file != nil && file.Size == 6 && file.OwnerID == ownerID
	})).Return(nil)
	var removed string
	f.store.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key string) error { removed = key; return nil })
	type result struct {
		file *domain.File
		err  error
	}
	results := make(chan result, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			file, err := f.service.Upload(ctx, ownerID, domain.Upload{Name: "data.bin", Body: strings.NewReader("123456")})
			results <- result{file: file, err: err}
		})
	}
	workers.Wait()
	close(results)
	var successes, rejected int
	var kept string
	for result := range results {
		if result.err == nil && result.file != nil {
			successes++
			kept = result.file.ObjectKey
		} else {
			requireError(t, result.err, domain.ErrQuotaExceeded)
			if result.file != nil {
				t.Fatal("rejected upload returned a file")
			}
			rejected++
		}
	}
	if successes != 1 || rejected != 1 || removed == "" || removed == kept {
		t.Fatalf("successes=%d, rejected=%d, kept=%q, removed=%q", successes, rejected, kept, removed)
	}
}

func TestPrivateOperationsRespectOwnerLookup(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*s3.Service, context.Context) error
	}{
		{"download", func(s *s3.Service, ctx context.Context) error {
			_, err := s.Download(ctx, otherOwnerID, fileID)
			return err
		}},
		{"delete", func(s *s3.Service, ctx context.Context) error { return s.Delete(ctx, otherOwnerID, fileID) }},
		{"share", func(s *s3.Service, ctx context.Context) error {
			_, err := s.Share(ctx, otherOwnerID, fileID)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().FileByID(gomock.Any(), otherOwnerID, fileID).Return(nil, domain.ErrNotFound)
			requireError(t, tc.run(f.service, t.Context()), domain.ErrNotFound)
		})
	}
}

func TestInvalidFileIDPreventsRepositoryAndStorageCalls(t *testing.T) {
	for _, operation := range []string{"download", "delete", "share", "unshare", "rename"} {
		t.Run(operation, func(t *testing.T) {
			f := newFixture(t)
			var err error
			switch operation {
			case "download":
				_, err = f.service.Download(t.Context(), ownerID, "bad-id")
			case "delete":
				err = f.service.Delete(t.Context(), ownerID, "bad-id")
			case "share":
				_, err = f.service.Share(t.Context(), ownerID, "bad-id")
			case "unshare":
				err = f.service.Unshare(t.Context(), ownerID, "bad-id")
			case "rename":
				err = f.service.Rename(t.Context(), ownerID, "bad-id", "new.bin")
			}
			requireError(t, err, domain.ErrNotFound)
		})
	}
}

func TestRenameOnlyChangesDisplayName(t *testing.T) {
	f := newFixture(t)
	f.repo.EXPECT().RenameFile(gomock.Any(), ownerID, fileID, "new.bin").Return(nil)
	requireError(t, f.service.Rename(t.Context(), ownerID, fileID, `C:\folder\new.bin`), nil)
}

func TestRenameRejectsInvalidDisplayName(t *testing.T) {
	f := newFixture(t)
	requireError(t, f.service.Rename(t.Context(), ownerID, fileID, "bad\nname"), domain.ErrInvalidArgument)
}

func TestPublicDownloadRejectsEmptyToken(t *testing.T) {
	f := newFixture(t)
	download, err := f.service.PublicDownload(t.Context(), "")
	requireError(t, err, domain.ErrNotFound)
	if download != nil {
		t.Fatal("empty token returned a download")
	}
}

func TestDownloadPreservesBytesAndDetectsTruncation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		want error
	}{
		{"complete binary", []byte{0, 255, 0, 128, 10}, nil},
		{"truncated object", []byte{0, 255}, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			file := sampleFile()
			f.repo.EXPECT().FileByID(gomock.Any(), ownerID, fileID).Return(file, nil)
			f.store.EXPECT().Get(gomock.Any(), file.ObjectKey).Return(io.NopCloser(bytes.NewReader(tc.body)), nil)
			download, err := f.service.Download(t.Context(), ownerID, fileID)
			requireError(t, err, nil)
			data, err := readDownload(t, download)
			requireError(t, err, tc.want)
			if !bytes.Equal(data, tc.body) {
				t.Fatalf("download bytes = %x, want %x", data, tc.body)
			}
		})
	}
}

func TestDownloadOnlyForgetsMissingObjects(t *testing.T) {
	for _, tc := range []struct {
		name       string
		storageErr error
		forget     bool
	}{
		{"missing object", domain.ErrNotFound, true},
		{"temporary outage", domain.ErrUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			file := sampleFile()
			f.repo.EXPECT().FileByID(gomock.Any(), ownerID, fileID).Return(file, nil)
			get := f.store.EXPECT().Get(gomock.Any(), file.ObjectKey).Return(nil, tc.storageErr)
			if tc.forget {
				remove := f.repo.EXPECT().DeleteFileByKey(gomock.Any(), file.ObjectKey).Return(file, nil).After(get)
				f.repo.EXPECT().ReleaseSpace(gomock.Any(), ownerID, file.Size).Return(nil).After(remove)
			}
			download, err := f.service.Download(t.Context(), ownerID, fileID)
			requireError(t, err, tc.storageErr)
			if download != nil {
				t.Fatal("unavailable object returned a download")
			}
		})
	}
}

func TestShareCreatesAndReusesToken(t *testing.T) {
	f := newFixture(t)
	file := sampleFile()
	f.repo.EXPECT().FileByID(gomock.Any(), ownerID, fileID).DoAndReturn(func(_ context.Context, _, _ string) (*domain.File, error) {
		copy := *file
		return &copy, nil
	}).Times(2)
	f.repo.EXPECT().SetShareToken(gomock.Any(), ownerID, fileID, gomock.Any()).DoAndReturn(func(_ context.Context, _, _, token string) error {
		data, err := hex.DecodeString(token)
		requireError(t, err, nil)
		if len(data) != 16 {
			t.Fatalf("public token has %d bytes, want 16", len(data))
		}
		file.ShareToken = token
		return nil
	})
	first, err := f.service.Share(t.Context(), ownerID, fileID)
	requireError(t, err, nil)
	second, err := f.service.Share(t.Context(), ownerID, fileID)
	requireError(t, err, nil)
	if first.Token == "" || *first != *second || first.URL != "/api/public/"+first.Token {
		t.Fatalf("share links differ or are invalid: %v, %v", first, second)
	}
}

func TestShareDoesNotReturnUnsavedLink(t *testing.T) {
	f := newFixture(t)
	want := errors.New("metadata unavailable")
	f.repo.EXPECT().FileByID(gomock.Any(), ownerID, fileID).Return(sampleFile(), nil)
	f.repo.EXPECT().SetShareToken(gomock.Any(), ownerID, fileID, gomock.Any()).Return(want)
	link, err := f.service.Share(t.Context(), ownerID, fileID)
	requireError(t, err, want)
	if link != nil {
		t.Fatal("unsaved token returned as a public link")
	}
}

func TestPublicDownloadAndRevocation(t *testing.T) {
	f := newFixture(t)
	file := sampleFile()
	const token = "public-token"
	lookup := f.repo.EXPECT().FileByShareToken(gomock.Any(), token).Return(file, nil)
	get := f.store.EXPECT().Get(gomock.Any(), file.ObjectKey).Return(io.NopCloser(strings.NewReader("hello")), nil).After(lookup)
	download, err := f.service.PublicDownload(t.Context(), token)
	requireError(t, err, nil)
	data, err := readDownload(t, download)
	requireError(t, err, nil)
	if string(data) != "hello" {
		t.Fatalf("public download = %q", data)
	}
	revoke := f.repo.EXPECT().SetShareToken(gomock.Any(), ownerID, fileID, "").Return(nil).After(get)
	requireError(t, f.service.Unshare(t.Context(), ownerID, fileID), nil)
	f.repo.EXPECT().FileByShareToken(gomock.Any(), token).Return(nil, domain.ErrNotFound).After(revoke)
	download, err = f.service.PublicDownload(t.Context(), token)
	requireError(t, err, domain.ErrNotFound)
	if download != nil {
		t.Fatal("revoked link returned a download")
	}
}

func TestDeleteOrderAndWebhookRace(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		storageErr, metadataErr error
	}{
		{"normal deletion", nil, nil},
		{"storage failure leaves metadata", domain.ErrUnavailable, nil},
		{"webhook already removed metadata", nil, domain.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			file := sampleFile()
			f.repo.EXPECT().FileByID(gomock.Any(), ownerID, fileID).Return(file, nil)
			remove := f.store.EXPECT().Delete(gomock.Any(), file.ObjectKey).Return(tc.storageErr)
			if tc.storageErr == nil {
				remove = f.repo.EXPECT().DeleteFile(gomock.Any(), ownerID, fileID).Return(file, tc.metadataErr).After(remove)
				if tc.metadataErr == nil {
					f.repo.EXPECT().ReleaseSpace(gomock.Any(), ownerID, file.Size).Return(nil).After(remove)
				}
			}
			requireError(t, f.service.Delete(t.Context(), ownerID, fileID), tc.storageErr)
		})
	}
}
