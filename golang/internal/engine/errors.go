package engine

import "errors"

// Typed errors mirroring engine.py exception hierarchy 1:1.

type MuseAuthError struct {
	Msg string
}

func (e *MuseAuthError) Error() string { return e.Msg }

type MuseGenerationError struct {
	Msg string
}

func (e *MuseGenerationError) Error() string { return e.Msg }

type MuseProxyError struct {
	Msg string
}

func (e *MuseProxyError) Error() string { return e.Msg }

type MuseSessionUnavailable struct {
	Msg        string
	Cookies    map[string]string
	CookiesExp map[string]int64
	Rotated    bool
}

func (e *MuseSessionUnavailable) Error() string { return e.Msg }

type MuseModelRefusalError struct {
	Msg string
}

func (e *MuseModelRefusalError) Error() string { return e.Msg }

type MuseServiceBusyError struct {
	Msg string
}

func (e *MuseServiceBusyError) Error() string { return e.Msg }

type RefImageSafetyError struct {
	Msg string
}

func (e *RefImageSafetyError) Error() string { return e.Msg }

type GenerationCancelledError struct {
	Msg string
}

func (e *GenerationCancelledError) Error() string { return e.Msg }

func IsAuthError(err error) bool {
	var e *MuseAuthError
	return errors.As(err, &e)
}

func IsProxyError(err error) bool {
	var e *MuseProxyError
	return errors.As(err, &e)
}

func IsServiceBusyError(err error) bool {
	var e *MuseServiceBusyError
	return errors.As(err, &e)
}

func IsModelRefusalError(err error) bool {
	var e *MuseModelRefusalError
	return errors.As(err, &e)
}

func IsRefSafetyError(err error) bool {
	var e *RefImageSafetyError
	return errors.As(err, &e)
}

func IsCancelledError(err error) bool {
	var e *GenerationCancelledError
	return errors.As(err, &e)
}
