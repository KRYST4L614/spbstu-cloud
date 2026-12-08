package s3_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.uber.org/mock/gomock"

	"cloud/internal/domain"
	"cloud/pkg/auth"
)

func TestRegisterValidatesCredentialsBeforeSaving(t *testing.T) {
	for _, tc := range []struct{ name, login, password string }{
		{"empty login", "", "password123"},
		{"short login", "ab", "password123"},
		{"long login", strings.Repeat("a", 33), "password123"},
		{"email is not a login", "aboba@example.com", "password123"},
		{"spaces in login", "a boba", "password123"},
		{"non-ASCII login", "абоба", "password123"},
		{"path separator", "../aboba", "password123"},
		{"short password", "aboba", "1234567"},
		{"long password", "aboba", strings.Repeat("a", 73)},
		{"password limit counts UTF-8 bytes", "aboba", strings.Repeat("я", 37)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			session, err := f.service.Register(t.Context(), domain.Credentials{Login: tc.login, Password: tc.password})
			requireError(t, err, domain.ErrInvalidArgument)
			if session != nil {
				t.Fatal("invalid credentials produced a session")
			}
		})
	}
}

func TestRegisterNormalizesLoginHashesPasswordAndIssuesSession(t *testing.T) {
	f := newFixture(t)
	const password = "password123"
	f.repo.EXPECT().CreateUser(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, user *domain.User) error {
		if user.Login != "aboba" || user.QuotaBytes != 100 {
			t.Fatalf("registered user = %+v", user)
		}
		if user.PasswordHash == password || !auth.CheckPassword(user.PasswordHash, password) {
			t.Fatal("password was not hashed correctly")
		}
		user.ID = ownerID
		return nil
	})
	session, err := f.service.Register(t.Context(), domain.Credentials{Login: "  AbObA  ", Password: password})
	requireError(t, err, nil)
	if session == nil || session.User.ID != ownerID {
		t.Fatalf("session = %+v", session)
	}
	owner, err := f.service.Authenticate(session.Token)
	requireError(t, err, nil)
	if owner != ownerID {
		t.Fatalf("authenticated owner = %q", owner)
	}
}

func TestLoginDoesNotRevealWhetherAccountExists(t *testing.T) {
	hash, err := auth.HashPassword("correct-password")
	requireError(t, err, nil)
	for _, tc := range []struct {
		name      string
		user      *domain.User
		lookupErr error
	}{
		{"unknown account", nil, domain.ErrNotFound},
		{"wrong password", &domain.User{ID: ownerID, PasswordHash: hash}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().UserByLogin(gomock.Any(), "aboba").Return(tc.user, tc.lookupErr)
			session, err := f.service.Login(t.Context(), domain.Credentials{Login: " ABOBA ", Password: "wrong-password"})
			requireError(t, err, domain.ErrUnauthenticated)
			if err.Error() != "Invalid login or password" || session != nil {
				t.Fatalf("login exposed account state: session=%v, error=%v", session, err)
			}
		})
	}
}

func TestLoginStorageFailureIsNotReportedAsInvalidPassword(t *testing.T) {
	f := newFixture(t)
	f.repo.EXPECT().UserByLogin(gomock.Any(), "aboba").Return(nil, domain.ErrUnavailable)
	session, err := f.service.Login(t.Context(), domain.Credentials{Login: "aboba", Password: "password123"})
	requireError(t, err, domain.ErrUnavailable)
	if session != nil {
		t.Fatal("failed login returned a session")
	}
}

func TestRegisterDoesNotIssueSessionForDuplicateAccount(t *testing.T) {
	f := newFixture(t)
	f.repo.EXPECT().CreateUser(gomock.Any(), gomock.Cond(func(user *domain.User) bool { return user.Login == "aboba" })).Return(domain.ErrDuplicate)
	session, err := f.service.Register(t.Context(), domain.Credentials{Login: "ABOBA", Password: "password123"})
	requireError(t, err, domain.ErrDuplicate)
	if session != nil {
		t.Fatal("duplicate account received a session")
	}
}

func TestRegisterAcceptsLoginBoundariesAndAllowedSymbols(t *testing.T) {
	for _, login := range []string{"abc", strings.Repeat("a", 32), "user_1-2.3"} {
		t.Run(login, func(t *testing.T) {
			f := newFixture(t)
			f.repo.EXPECT().CreateUser(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, user *domain.User) error {
				if user.Login != login {
					t.Fatalf("stored login = %q, want %q", user.Login, login)
				}
				user.ID = ownerID
				return nil
			})
			_, err := f.service.Register(t.Context(), domain.Credentials{Login: login, Password: "password123"})
			requireError(t, err, nil)
		})
	}
}

func TestLoginRejectsInvalidLoginWithoutRepositoryLookup(t *testing.T) {
	for _, login := range []string{"", "ab", strings.Repeat("a", 33), "aboba@example.com", "абоба", "a boba"} {
		t.Run(login, func(t *testing.T) {
			f := newFixture(t)
			session, err := f.service.Login(t.Context(), domain.Credentials{Login: login, Password: "password123"})
			requireError(t, err, domain.ErrUnauthenticated)
			if session != nil {
				t.Fatal("invalid login received a session")
			}
		})
	}
}

func TestLoginIssuesSessionForCorrectPassword(t *testing.T) {
	f := newFixture(t)
	hash, err := auth.HashPassword("correct-password")
	requireError(t, err, nil)
	f.repo.EXPECT().UserByLogin(gomock.Any(), "aboba").Return(&domain.User{ID: ownerID, PasswordHash: hash}, nil)
	session, err := f.service.Login(t.Context(), domain.Credentials{Login: " ABOBA ", Password: "correct-password"})
	requireError(t, err, nil)
	if session == nil {
		t.Fatal("successful login returned no session")
	}
	owner, err := f.service.Authenticate(session.Token)
	requireError(t, err, nil)
	if owner != ownerID {
		t.Fatalf("authenticated owner = %q", owner)
	}
}

func TestAuthenticateRejectsInvalidTokensAndSubjects(t *testing.T) {
	invalidSubject, _, err := auth.New(testSecret, time.Hour).Issue("not-a-user-id")
	requireError(t, err, nil)
	forged, _, err := auth.New("different-signing-secret", time.Hour).Issue(ownerID)
	requireError(t, err, nil)
	for _, token := range []string{"", "malformed-token", invalidSubject, forged} {
		t.Run(token, func(t *testing.T) {
			f := newFixture(t)
			owner, err := f.service.Authenticate(token)
			requireError(t, err, domain.ErrUnauthenticated)
			if owner != "" {
				t.Fatalf("invalid token returned owner %q", owner)
			}
		})
	}
}
