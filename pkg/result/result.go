package result

type Result[T any] struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    T      `json:"data"`
	Code    int    `json:"code"`
	// Err is the failure behind Message, kept for the trace it may carry.
	Err error `json:"-"`
}

func NewResult[T any](success bool, message string, data T, code int) *Result[T] {
	return &Result[T]{
		Success: success,
		Message: message,
		Data:    data,
		Code:    code,
	}
}

func NewSuccessResult[T any](data T) *Result[T] {
	return NewResult(true, "success", data, 200)
}

func NewErrorResult[T any](message string, code int, errData T) *Result[T] {
	return NewResult(false, message, errData, code)
}

// NewFailure is NewErrorResult for an error, which stays available as Err.
func NewFailure[T any](err error, code int, errData T) *Result[T] {
	res := NewErrorResult(err.Error(), code, errData)
	res.Err = err
	return res
}

func NewErrorResultAny(message string, code int) *Result[any] {
	return NewResult[any](false, message, nil, code)
}
