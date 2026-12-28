package apiwire

import (
	"net/http"
	"reflect"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
)

const (
	// LimitParam names the shared pagination query/form parameter.
	LimitParam = "limit"

	QueryParamLocation   = "query"
	APIKeySecurityScheme = "apiKey"

	ETagHeaderName      = "ETag"
	IfMatchHeaderName   = "If-Match"
	HeaderParamLocation = "header"
	PathKey             = "path"

	// FormatInt64 is the OpenAPI schema format for 64-bit identifiers.
	FormatInt64 = "int64"
)

func WithAPIKeySecurity(op huma.Operation) huma.Operation {
	op.Security = []map[string][]string{
		{APIKeySecurityScheme: {}},
	}
	return op
}

func PathStringParam(name, doc string) *huma.Param {
	return Param(name, PathKey, huma.TypeString, doc, true)
}

func PathIntegerParam(doc string) *huma.Param {
	return PathNamedIntegerParam("id", doc)
}

func PathNamedIntegerParam(name, doc string) *huma.Param {
	p := Param(name, PathKey, huma.TypeInteger, doc, true)
	p.Schema.Format = FormatInt64
	return p
}

func QueryStringParam(name, doc string, required bool) *huma.Param {
	return Param(name, QueryParamLocation, huma.TypeString, doc, required)
}

func QueryIntegerParam(name, doc string) *huma.Param {
	p := Param(name, QueryParamLocation, huma.TypeInteger, doc, false)
	p.Schema.Format = FormatInt64
	return p
}

func QueryIntegerArrayParam(name, doc string) *huma.Param {
	p := Param(name, QueryParamLocation, huma.TypeArray, doc, false)
	p.Schema.Items = &huma.Schema{Type: huma.TypeInteger, Format: FormatInt64}
	return p
}

func QueryRefArrayParam(name, doc string) *huma.Param {
	p := Param(name, QueryParamLocation, huma.TypeArray, doc, false)
	p.Schema.Items = &huma.Schema{Type: huma.TypeString}
	return p
}

func QueryRequiredIntegerParam(name, doc string) *huma.Param {
	p := QueryIntegerParam(name, doc)
	p.Required = true
	return p
}

func QueryBooleanParam(name, doc string) *huma.Param {
	return Param(name, QueryParamLocation, huma.TypeBoolean, doc, false)
}

func QueryNumberParam(name, doc string) *huma.Param {
	return Param(name, QueryParamLocation, huma.TypeNumber, doc, false)
}

func Param(name, in, typ, doc string, required bool) *huma.Param {
	return &huma.Param{
		Name:        name,
		In:          in,
		Description: doc,
		Required:    required,
		Schema:      &huma.Schema{Type: typ},
	}
}

func JSONRequestBodyFor[T any](api huma.API) *huma.RequestBody {
	return &huma.RequestBody{
		Required: true,
		Content: map[string]*huma.MediaType{
			JSONMediaType: {Schema: SchemaFor[T](api)},
		},
	}
}

func JSONResponsesFor[T any](api huma.API, successStatuses ...int) map[string]*huma.Response {
	if len(successStatuses) == 0 {
		successStatuses = []int{http.StatusOK}
	}
	responses := make(map[string]*huma.Response, len(successStatuses)+1)
	for _, status := range successStatuses {
		responses[HTTPStatusKey(status)] = &huma.Response{
			Description: http.StatusText(status),
			Content: map[string]*huma.MediaType{
				JSONMediaType: {Schema: SchemaFor[T](api)},
			},
		}
	}
	responses["default"] = ErrorResponseFor(api)
	return responses
}

func OneOfJSONResponses(api huma.API, responseTypes ...reflect.Type) map[string]*huma.Response {
	oneOf := make([]*huma.Schema, 0, len(responseTypes))
	for _, typ := range responseTypes {
		oneOf = append(oneOf, api.OpenAPI().Components.Schemas.Schema(typ, true, ""))
	}
	return map[string]*huma.Response{
		HTTPStatusKey(http.StatusOK): {
			Description: http.StatusText(http.StatusOK),
			Content: map[string]*huma.MediaType{
				JSONMediaType: {Schema: &huma.Schema{OneOf: oneOf}},
			},
		},
		"default": ErrorResponseFor(api),
	}
}

func BinaryResponsesFor(api huma.API, contentType string, errorStatuses ...int) map[string]*huma.Response {
	responses := map[string]*huma.Response{
		HTTPStatusKey(http.StatusOK): {
			Description: http.StatusText(http.StatusOK),
			Content: map[string]*huma.MediaType{
				contentType: {Schema: &huma.Schema{Type: huma.TypeString, Format: "binary"}},
			},
		},
		"default": ErrorResponseFor(api),
	}
	for _, status := range errorStatuses {
		responses[HTTPStatusKey(status)] = ErrorResponseFor(api)
	}
	return responses
}

func NDJSONResponsesFor[T any](api huma.API) map[string]*huma.Response {
	return map[string]*huma.Response{
		HTTPStatusKey(http.StatusOK): {
			Description: http.StatusText(http.StatusOK),
			Content: map[string]*huma.MediaType{
				"application/x-ndjson": {Schema: SchemaFor[T](api)},
			},
		},
		"default": ErrorResponseFor(api),
	}
}

func ErrorResponseFor(api huma.API) *huma.Response {
	return &huma.Response{
		Description: "Error",
		Content: map[string]*huma.MediaType{
			JSONMediaType: {Schema: SchemaFor[ErrorResponse](api)},
		},
	}
}

func SchemaFor[T any](api huma.API) *huma.Schema {
	return api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[T](), true, "")
}

func RegisterRawRoute(api huma.API, op huma.Operation, handler http.HandlerFunc) {
	if op.RequestBody != nil && len(op.RequestBody.Content) > 0 {
		handler = enforceRequestMediaType(op.RequestBody.Content, handler)
	}
	if op.Responses == nil {
		status := http.StatusOK
		if op.Method == http.MethodHead {
			status = http.StatusOK
		}
		op.Responses = RawHumaResponses(status)
	}

	if documenter, ok := api.(huma.OperationDocumenter); ok {
		documenter.DocumentOperation(&op)
	} else if !op.Hidden {
		api.OpenAPI().AddOperation(&op)
	}

	handlerWithMiddleware := api.Middlewares().Handler(op.Middlewares.Handler(func(ctx huma.Context) {
		req, w := humago.Unwrap(ctx)
		handler(w, req)
	}))
	api.Adapter().Handle(&op, handlerWithMiddleware)
}

func RawHumaResponses(successStatuses ...int) map[string]*huma.Response {
	responses := make(map[string]*huma.Response, len(successStatuses)+1)
	for _, status := range successStatuses {
		responses[HTTPStatusKey(status)] = &huma.Response{Description: http.StatusText(status)}
	}
	responses["default"] = &huma.Response{Description: "Error"}
	return responses
}

func HTTPStatusKey(status int) string {
	return strconv.Itoa(status)
}

func AddErrorResponses(api huma.API, responses map[string]*huma.Response, statuses ...int) {
	for _, status := range statuses {
		responses[HTTPStatusKey(status)] = ErrorResponseFor(api)
	}
}

func NewOperation(operationID, method, path, summary string) huma.Operation {
	return WithAPIKeySecurity(huma.Operation{
		OperationID: operationID,
		Method:      method,
		Path:        path,
		Tags:        []string{"API"},
		Summary:     summary,
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError},
	})
}
