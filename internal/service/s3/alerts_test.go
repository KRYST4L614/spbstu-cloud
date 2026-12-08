package s3_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	"cloud/internal/domain"
)

func TestQuotaWarningThreshold(t *testing.T) {
	for _, tc := range []struct {
		name        string
		quota, used int64
		warning     bool
	}{
		{"below 80 percent", 100, 79, false},
		{"exactly 80 percent", 100, 80, true},
		{"above quota", 100, 120, true},
		{"fractional threshold rounds up", 6, 4, false},
		{"fractional threshold reached", 6, 5, true},
		{"one byte unused", 1, 0, false},
		{"one byte full", 1, 1, true},
		{"zero quota", 0, 100, false},
		{"large quota below threshold", math.MaxInt64, 7378697629483820645, false},
		{"large quota at threshold", math.MaxInt64, 7378697629483820646, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: tc.quota, UsedBytes: tc.used}, nil)
			f.repo.EXPECT().ListAlerts(gomock.Any(), ownerID, int64(100)).Return(nil, nil)
			alerts, err := f.service.ListAlerts(t.Context(), ownerID)
			requireError(t, err, nil)
			if (len(alerts) == 1) != tc.warning || len(alerts) > 1 {
				t.Fatalf("alerts = %v, want warning %v", alerts, tc.warning)
			}
			if tc.warning && (alerts[0].Name != "StorageUsageHigh" || alerts[0].OwnerID != ownerID || alerts[0].Status != "firing") {
				t.Fatalf("invalid personal quota warning: %+v", alerts[0])
			}
		})
	}
}

func TestListAlertsFiltersOwnersAndStaleQuotaWarnings(t *testing.T) {
	f := newFixture(t)
	f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: 100, UsedBytes: 85}, nil)
	f.repo.EXPECT().ListAlerts(gomock.Any(), ownerID, int64(100)).Return([]domain.Alert{
		{OwnerID: "", Name: "GlobalAlert"},
		{OwnerID: otherOwnerID, Name: "OtherUserAlert"},
		{OwnerID: ownerID, Name: "StorageUsageHigh", Status: "resolved", Summary: "stale quota"},
		{OwnerID: ownerID, Name: "APIUnavailable", Status: "firing"},
	}, nil)
	alerts, err := f.service.ListAlerts(t.Context(), ownerID)
	requireError(t, err, nil)
	if len(alerts) != 2 || alerts[0].Name != "StorageUsageHigh" || alerts[0].Status != "firing" || alerts[1].Name != "APIUnavailable" {
		t.Fatalf("personal alerts = %+v", alerts)
	}
}

func TestListAlertsKeepsQuotaWarningWithinLimit(t *testing.T) {
	f := newFixture(t)
	f.repo.EXPECT().UserByID(gomock.Any(), ownerID).Return(&domain.User{QuotaBytes: 100, UsedBytes: 90}, nil)
	stored := make([]domain.Alert, 100)
	for i := range stored {
		stored[i] = domain.Alert{OwnerID: ownerID, Name: "APIUnavailable"}
	}
	f.repo.EXPECT().ListAlerts(gomock.Any(), ownerID, int64(100)).Return(stored, nil)
	alerts, err := f.service.ListAlerts(t.Context(), ownerID)
	requireError(t, err, nil)
	if len(alerts) != 100 || alerts[0].Name != "StorageUsageHigh" {
		t.Fatalf("bounded alerts = %+v", alerts)
	}
}

func TestReceiveAlertsUsesValidatedOwnerLabel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		labels    map[string]string
		wantOwner string
	}{
		{"valid uppercase ID", map[string]string{"user_id": "ABCDEFABCDEFABCDEFABCDEF"}, "abcdefabcdefabcdefabcdef"},
		{"invalid ID", map[string]string{"user_id": "not-an-id"}, ""},
		{"missing ID", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().UpsertAlert(gomock.Any(), gomock.Cond(func(alert *domain.Alert) bool {
				return alert != nil && alert.OwnerID == tc.wantOwner && alert.Name == "APIUnavailable"
			})).Return(nil)
			requireError(t, f.service.ReceiveAlerts(t.Context(), []domain.Alert{{Name: "APIUnavailable", OwnerID: otherOwnerID, Labels: tc.labels}}), nil)
		})
	}
}

func TestReceiveAlertsIgnoresExternalQuotaWarning(t *testing.T) {
	f := newFixture(t)
	err := f.service.ReceiveAlerts(t.Context(), []domain.Alert{{Name: "StorageUsageHigh", Labels: map[string]string{"user_id": ownerID}}})
	requireError(t, err, nil)
}

func TestReceiveAlertsStopsOnStorageFailure(t *testing.T) {
	f := newFixture(t)
	f.repo.EXPECT().UpsertAlert(gomock.Any(), gomock.Any()).Return(errors.New("database failure"))
	err := f.service.ReceiveAlerts(t.Context(), []domain.Alert{{Name: "FirstAlert"}, {Name: "SecondAlert"}})
	requireError(t, err, domain.ErrUnavailable)
	if strings.Contains(err.Error(), "database failure") {
		t.Fatal("internal database error exposed to the caller")
	}
}

func TestStorageEventsIgnoreUnrelatedRecordsAndReleaseQuotaOnce(t *testing.T) {
	f := newFixture(t)
	file := sampleFile()
	f.store.EXPECT().Bucket().Return("cloud-files").AnyTimes()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	first := f.repo.EXPECT().DeleteFileByKey(gomock.Any(), file.ObjectKey).DoAndReturn(func(ctx context.Context, _ string) (*domain.File, error) {
		requireError(t, ctx.Err(), nil)
		return file, nil
	})
	release := f.repo.EXPECT().ReleaseSpace(gomock.Any(), ownerID, file.Size).DoAndReturn(func(ctx context.Context, _ string, _ int64) error {
		requireError(t, ctx.Err(), nil)
		return nil
	}).After(first)
	f.repo.EXPECT().DeleteFileByKey(gomock.Any(), file.ObjectKey).Return(nil, domain.ErrNotFound).After(release)
	notification := domain.StorageNotification{Records: []domain.StorageEvent{
		{Name: "s3:ObjectCreated:Put", Bucket: "cloud-files", Key: "created"},
		{Name: "s3:ObjectRemoved:Delete", Bucket: "another-bucket", Key: "foreign"},
		{Name: "s3:ObjectRemoved:Delete", Bucket: "cloud-files", Key: file.ObjectKey},
		{Name: "s3:ObjectRemoved:Delete", Bucket: "cloud-files", Key: file.ObjectKey},
	}}
	requireError(t, f.service.ReceiveStorageEvents(ctx, notification), nil)
}

func TestStorageEventFailureStopsBatch(t *testing.T) {
	for _, stage := range []string{"metadata", "quota"} {
		t.Run(stage, func(t *testing.T) {
			f := newFixture(t)
			file := sampleFile()
			want := errors.New("database unavailable")
			f.store.EXPECT().Bucket().Return("cloud-files")
			if stage == "metadata" {
				f.repo.EXPECT().DeleteFileByKey(gomock.Any(), file.ObjectKey).Return(nil, want)
			} else {
				remove := f.repo.EXPECT().DeleteFileByKey(gomock.Any(), file.ObjectKey).Return(file, nil)
				f.repo.EXPECT().ReleaseSpace(gomock.Any(), ownerID, file.Size).Return(want).After(remove)
			}
			record := domain.StorageEvent{Name: "s3:ObjectRemoved:Delete", Bucket: "cloud-files", Key: file.ObjectKey}
			err := f.service.ReceiveStorageEvents(t.Context(), domain.StorageNotification{Records: []domain.StorageEvent{record, record}})
			requireError(t, err, want)
		})
	}
}
