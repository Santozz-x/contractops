package api

import "github.com/gin-gonic/gin"

// errorBody is the uniform error envelope of every non-2xx answer.
type errorBody struct {
	Error struct {
		Code          string `json:"code"`
		Message       string `json:"message"`
		CorrelationID string `json:"correlation_id"`
		Details       any    `json:"details,omitempty"`
	} `json:"error"`
}

// fail writes the uniform error. Messages are written by us and never echo
// request values (arguments can be sensitive); details, when present, name
// fields, not values.
func (s *Server) fail(c *gin.Context, status int, code, message string, details ...any) {
	var b errorBody
	b.Error.Code, b.Error.Message, b.Error.CorrelationID = code, message, cidOf(c)
	if len(details) > 0 {
		b.Error.Details = details[0]
	}
	c.AbortWithStatusJSON(status, b)
}
