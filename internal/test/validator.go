package test

// BodyValidator is an abstract interface for defining validators for response bodies
type BodyValidator interface {
	// Validate returns nil if the body is valid. If the body isn't valid, a descriptive error is returned.
	Validate(body []byte) error
}
