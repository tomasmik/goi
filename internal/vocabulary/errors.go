package vocabulary

import (
	"errors"
	"fmt"
)

var (
	ErrDuplicate        = errors.New("vocabulary already exists")
	ErrInvalidInput     = errors.New("invalid vocabulary input")
	ErrRevisionConflict = errors.New("vocabulary content revision conflict")
)

type validationError string

func (err validationError) Error() string {
	return string(err)
}

func (err validationError) Is(target error) bool {
	return target == ErrInvalidInput
}

func (err validationError) UserMessage() string {
	return string(err)
}

type duplicateError struct {
	id int64
}

func (err duplicateError) Error() string {
	return fmt.Sprintf("vocabulary already exists as item %d", err.id)
}

func (err duplicateError) Is(target error) bool {
	return target == ErrDuplicate
}

func (err duplicateError) UserMessage() string {
	return err.Error()
}

type revisionConflictError struct{}

func (revisionConflictError) Error() string {
	return "vocabulary changed after the edit form was opened"
}

func (revisionConflictError) Is(target error) bool {
	return target == ErrRevisionConflict
}

func (revisionConflictError) UserMessage() string {
	return "This word changed after you opened the edit form. Your text and removal choices are still here; review them and save again to replace the newer version."
}
