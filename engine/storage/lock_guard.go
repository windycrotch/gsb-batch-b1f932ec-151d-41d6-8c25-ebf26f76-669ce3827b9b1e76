package storage

import (
	"errors"
	"fmt"
	"os"
)

type lockGuard struct {
	file   *os.File
	unlock func() error
}

func lockRecoveryGuard(lockPath string) (*lockGuard, error) {
	file, err := os.OpenFile(lockPath+".guard", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	unlock, err := lockGuardFile(file)
	if err != nil {
		closeErr := file.Close()
		return nil, errors.Join(err, closeErr)
	}
	return &lockGuard{file: file, unlock: unlock}, nil
}

func (g *lockGuard) Close() error {
	unlockErr := g.unlock()
	closeErr := g.file.Close()
	if err := errors.Join(unlockErr, closeErr); err != nil {
		return fmt.Errorf("release lock coordination file: %w", err)
	}
	return nil
}
