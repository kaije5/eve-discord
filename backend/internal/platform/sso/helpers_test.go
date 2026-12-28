package sso_test

import "github.com/kaije5/eve-discord/backend/internal/kernel/secret"

func secretOf(s string) secret.Secret { return secret.New(s) }
