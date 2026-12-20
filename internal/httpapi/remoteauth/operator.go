package remoteauth

import (
	"errors"
	"fmt"
	"time"
)

// Reasons ConfirmOperator refuses a password.
var (
	ErrNoPassword    = errors.New("no Nano password is set")
	ErrWrongPassword = errors.New("that password did not match")
)

// TooManyAttemptsError reports that password checks are paused after
// repeated wrong guesses.
type TooManyAttemptsError struct{ RetryAfter time.Duration }

func (e TooManyAttemptsError) Error() string {
	return fmt.Sprintf("too many wrong passwords; try again in %d minutes", int(e.RetryAfter.Minutes())+1)
}

// operatorLimitKey gives operator confirmations their own attempt window,
// apart from every browser's login attempts.
const operatorLimitKey = "\x00operator-confirmation"

// ConfirmOperator checks the Nano password before an action only the operator
// may take. Agents use the local listener without signing in, so the password,
// which no agent is given, is what tells the operator from them. Wrong guesses
// are limited the way wrong logins are.
func (a *Authenticator) ConfirmOperator(password string) error {
	configured, err := a.store.configured()
	if err != nil {
		return err
	}
	if !configured {
		return ErrNoPassword
	}
	if allowed, retry := a.limiter.allow(operatorLimitKey); !allowed {
		return TooManyAttemptsError{RetryAfter: retry}
	}
	valid, err := a.store.verifyPassword(password)
	if err != nil {
		return err
	}
	if !valid {
		a.limiter.failed(operatorLimitKey)
		return ErrWrongPassword
	}
	a.limiter.succeeded(operatorLimitKey)
	return nil
}
