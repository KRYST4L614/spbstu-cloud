package domain

import "strings"

func NormalizeLogin(value string) (string, bool) {
	login := strings.ToLower(strings.TrimSpace(value))
	if len(login) < 3 || len(login) > 32 {
		return "", false
	}
	for _, char := range login {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.' {
			continue
		}
		return "", false
	}
	return login, true
}
