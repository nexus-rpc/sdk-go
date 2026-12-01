package nexus

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// NoValue is a marker type for an operations that do not accept any input or return a value (nil).
//
//	nexus.NewSyncOperation("my-empty-operation", func(context.Context, nexus.NoValue, options, nexus.StartOperationOptions) (nexus.NoValue, error) {
//		return nil, nil
//	)}
type NoValue *struct{}

// OperationReference provides a typed interface for invoking operations. Every [Operation] is also an
// [OperationReference]. Callers may create references using [NewOperationReference] when the implementation is not
// available.
type OperationReference[I, O any] interface {
	Name() string
	// InputType the generic input type I for this operation.
	InputType() reflect.Type
	// OutputType the generic out type O for this operation.
	OutputType() reflect.Type
	// A type inference helper for implementations of this interface.
	inferType(I, O)
}

type operationReference[I, O any] string

// NewOperationReference creates an [OperationReference] with the provided type parameters and name.
// It provides typed interface for invoking operations when the implementation is not available to the caller.
func NewOperationReference[I, O any](name string) OperationReference[I, O] {
	return operationReference[I, O](name)
}

func (r operationReference[I, O]) Name() string {
	return string(r)
}

func (operationReference[I, O]) InputType() reflect.Type {
	var zero [0]I
	return reflect.TypeOf(zero).Elem()
}

func (operationReference[I, O]) OutputType() reflect.Type {
	var zero [0]O
	return reflect.TypeOf(zero).Elem()
}

func (operationReference[I, O]) inferType(I, O) {} //nolint:unused

// A RegisterableOperation is accepted in [OperationRegistry.Register].
// Embed [UnimplementedOperation] to implement it.
type RegisterableOperation interface {
	// Name of the operation. Used for invocation and registration.
	Name() string
	mustEmbedUnimplementedOperation()
}

// Operation is a handler for a single operation.
//
// Operation implementations must embed the [UnimplementedOperation].
//
// See [OperationHandler] for more information.
type Operation[I, O any] interface {
	RegisterableOperation
	OperationReference[I, O]
	OperationHandler[I, O]
}

// OperationHandler is the interface for the core operation methods. OperationHandler implementations must embed
// [UnimplementedOperation].
//
// All Operation methods can return a [HandlerError] to fail requests with a custom [HandlerErrorType] and structured [Failure].
// Arbitrary errors from handler methods are turned into [HandlerErrorTypeInternal], when using the Nexus SDK's
// HTTP handler, their details are logged and hidden from the caller. Other handler implementations may expose internal
// error information to callers.
type OperationHandler[I, O any] interface {
	// Start handles requests for starting an operation. Return [HandlerStartOperationResultSync] to respond
	// successfully - inline, or [HandlerStartOperationResultAsync] to indicate that an asynchronous operation was
	// started. Return an [OperationError] to indicate that an operation completed as failed or
	// canceled.
	Start(ctx context.Context, input I, options StartOperationOptions) (HandlerStartOperationResult[O], error)
	// Cancel handles requests to cancel an asynchronous operation.
	// Cancelation in Nexus is:
	//  1. asynchronous - returning from this method only ensures that cancelation is delivered, it may later be
	//  ignored by the underlying operation implemention.
	//  2. idempotent - implementors should ignore duplicate cancelations for the same operation.
	Cancel(ctx context.Context, token string, options CancelOperationOptions) error

	mustEmbedUnimplementedOperation()
}

type syncOperation[I, O any] struct {
	UnimplementedOperation[I, O]

	handler func(context.Context, I, StartOperationOptions) (O, error)
	name    string
}

// NewSyncOperation is a helper for creating a synchronous-only [Operation] from a given name and handler function.
func NewSyncOperation[I, O any](name string, handler func(ctx context.Context, input I, options StartOperationOptions) (O, error)) Operation[I, O] {
	return &syncOperation[I, O]{
		name:    name,
		handler: handler,
	}
}

// Name implements Operation.
func (h *syncOperation[I, O]) Name() string {
	return h.name
}

// Start implements Operation.
func (h *syncOperation[I, O]) Start(ctx context.Context, input I, options StartOperationOptions) (HandlerStartOperationResult[O], error) {
	o, err := h.handler(ctx, input, options)
	if err != nil {
		return nil, err
	}
	return &HandlerStartOperationResultSync[O]{Value: o}, err
}

// A Service is a container for a group of operations.
type Service struct {
	Name string

	operations     map[string]RegisterableOperation
	dynamicHandler OperationHandler[*LazyValue, any]
}

// NewService constructs a [Service].
func NewService(name string) *Service {
	return &Service{
		Name:       name,
		operations: make(map[string]RegisterableOperation),
	}
}

// Register one or more operations.
// Returns an error if duplicate operations were registered with the same name or when trying to register an operation
// with no name.
//
// Can be called multiple times and is not thread safe.
func (s *Service) Register(operations ...RegisterableOperation) error {
	var dups []string
	for _, op := range operations {
		if op.Name() == "" {
			return fmt.Errorf("tried to register an operation with no name")
		}
		if _, found := s.operations[op.Name()]; found {
			dups = append(dups, op.Name())
		} else {
			s.operations[op.Name()] = op
		}
	}
	if len(dups) > 0 {
		return fmt.Errorf("duplicate operations: %s", strings.Join(dups, ", "))
	}
	return nil
}

// MustRegister registers one or more operations.
// Panics if duplicate operations were registered with the same name or when trying to register an operation with no
// name.
//
// Can be called multiple times and is not thread safe.
func (s *Service) MustRegister(operations ...RegisterableOperation) {
	if err := s.Register(operations...); err != nil {
		panic(err)
	}
}

// Operation returns an operation by name, falling back to the dynamic handler if registered.
// The fallback dynamicOperation will be instantiated with the requested name and accepts a
// *[LazyValue] as input.
// Returns nil if no matching operation or dynamic handler is registered.
func (s *Service) Operation(name string) RegisterableOperation {
	if op := s.operations[name]; op != nil {
		return op
	}
	if s.dynamicHandler != nil {
		return &dynamicOperation{
			OperationHandler:   s.dynamicHandler,
			operationReference: operationReference[*LazyValue, any](name),
		}
	}
	return nil
}

// RegisterDynamic registers a single OperationHandler that can be used to handle
// operations not in the s.operations map.
//
// At runtime, any operation that comes to this service will be handled by the dynamicHandler
// registered here if it's not present in the s.operations map.
//
// RegisterDynamic can only be called once with a non-nil OperationHandler provided
// and is not thread safe.
//
// NOTE: Experimental
func (s *Service) RegisterDynamic(handler OperationHandler[*LazyValue, any]) error {
	if handler == nil {
		return errors.New("dynamic operation handler must not be nil")
	}
	if s.dynamicHandler != nil {
		return errors.New("dynamic operation handler already registered")
	}
	s.dynamicHandler = handler
	return nil
}

// dynamicOperation represents a fallback operation registered with [Service.RegisterDynamic].
// It also contains an operationReference, which we will instantiate with the requested
// operation name at runtime (via Service.Operation(name) function).
type dynamicOperation struct {
	OperationHandler[*LazyValue, any]
	operationReference[*LazyValue, any]
}

type dynamicHandlerKeyType struct{}

var dynamicHandlerKey = dynamicHandlerKeyType{}

// ExtractDynamicHandler returns the handler registered with [Service.RegisterDynamic] when it was selected for the
// current request. It returns false when a named operation was selected. Middleware and handlers can call it.
//
// NOTE: Experimental
func ExtractDynamicHandler(ctx context.Context) (OperationHandler[*LazyValue, any], bool) {
	handler, ok := ctx.Value(dynamicHandlerKey).(OperationHandler[*LazyValue, any])
	return handler, ok
}

func withDynamicHandler(ctx context.Context, op RegisterableOperation) context.Context {
	if dynamic, ok := op.(*dynamicOperation); ok {
		return context.WithValue(ctx, dynamicHandlerKey, dynamic.OperationHandler)
	}

	// This guard is to prevent the following case:
	// 1. ctx was initially used on an operation that dispatches the dynamic handler
	// 2. ctx then is reused (and the dynamicHandlerKey is now non-nil)
	// 3. now we dispatched to a named operation.
	// This would cause a situation where ctx has dynamicHandlerKey set from the initial
	// use in step 1, but now that we're in step 3, the operation was dispatched using
	// a named handler. In this case, we need to clear the dynamicHandlerKey so that
	// ExtractDynamicHandler returns `nil` since it wasn't selected.
	if ctx.Value(dynamicHandlerKey) != nil {
		return context.WithValue(ctx, dynamicHandlerKey, nil)
	}
	return ctx
}

// MiddlewareFunc is a function which receives an OperationHandler and returns another OperationHandler.
// If the middleware wants to stop the chain before any handler is called, it can return an error.
//
// To get [HandlerInfo] for the current handler, call [ExtractHandlerInfo] with the given context.
//
// NOTE: Experimental
type MiddlewareFunc func(ctx context.Context, next OperationHandler[any, any]) (OperationHandler[any, any], error)

// A ServiceRegistry registers services and constructs a [Handler] that dispatches operations requests to those services.
type ServiceRegistry struct {
	services   map[string]*Service
	middleware []MiddlewareFunc
}

// NewServiceRegistry constructs an empty [ServiceRegistry].
func NewServiceRegistry() *ServiceRegistry {
	return &ServiceRegistry{
		services:   make(map[string]*Service),
		middleware: make([]MiddlewareFunc, 0),
	}
}

// Register one or more service.
// Returns an error if duplicate operations were registered with the same name or when trying to register a service with
// no name.
//
// Can be called multiple times and is not thread safe.
func (r *ServiceRegistry) Register(services ...*Service) error {
	var dups []string
	for _, service := range services {
		if service.Name == "" {
			return fmt.Errorf("tried to register a service with no name")
		}
		if _, found := r.services[service.Name]; found {
			dups = append(dups, service.Name)
		} else {
			r.services[service.Name] = service
		}
	}
	if len(dups) > 0 {
		return fmt.Errorf("duplicate services: %s", strings.Join(dups, ", "))
	}
	return nil
}

// Register one or more service.
// Panics if duplicate operations were registered with the same name or when trying to register a service with no name.
//
// Can be called multiple times and is not thread safe.
func (r *ServiceRegistry) MustRegister(services ...*Service) {
	if err := r.Register(services...); err != nil {
		panic(err)
	}
}

// Use registers one or more middleware to be applied to all operation method invocations across all registered
// services. Middleware is applied in registration order. If called multiple times, newly registered middleware will be
// applied after any previously registered ones.
//
// NOTE: Experimental
func (s *ServiceRegistry) Use(middleware ...MiddlewareFunc) {
	s.middleware = append(s.middleware, middleware...)
}

// NewHandler creates a [Handler] that dispatches requests to registered operations based on their name.
func (r *ServiceRegistry) NewHandler() (Handler, error) {
	if len(r.services) == 0 {
		return nil, errors.New("must register at least one service")
	}
	for _, service := range r.services {
		if len(service.operations) == 0 && service.dynamicHandler == nil {
			return nil, fmt.Errorf("service %q has no operations registered", service.Name)
		}
	}

	return &registryHandler{services: r.services, middlewares: r.middleware}, nil
}

type registryHandler struct {
	UnimplementedHandler

	services    map[string]*Service
	middlewares []MiddlewareFunc
}

func (r *registryHandler) wrapHandler(ctx context.Context, handler OperationHandler[any, any]) (OperationHandler[any, any], error) {
	for _, middleware := range slices.Backward(r.middlewares) {
		var err error
		handler, err = middleware(ctx, handler)
		if err != nil {
			return nil, err
		}
	}
	return handler, nil
}

func (r *registryHandler) resolve(service, operation string) (RegisterableOperation, error) {
	s := r.services[service]
	if s == nil {
		return nil, NewHandlerErrorf(HandlerErrorTypeNotFound, "service %q not found", service)
	}
	op := s.Operation(operation)
	if op == nil {
		return nil, NewHandlerErrorf(HandlerErrorTypeNotFound, "operation %q not found", operation)
	}
	return op, nil
}

// CancelOperation implements Handler.
func (r *registryHandler) CancelOperation(ctx context.Context, service, operation, token string, options CancelOperationOptions) error {
	op, err := r.resolve(service, operation)
	if err != nil {
		return err
	}
	ctx = withDynamicHandler(ctx, op)
	handler, err := r.wrapHandler(ctx, &rootOperationHandler{h: op})
	if err != nil {
		return err
	}
	return handler.Cancel(ctx, token, options)
}

// StartOperation implements Handler.
func (r *registryHandler) StartOperation(ctx context.Context, service, operation string, input *LazyValue, options StartOperationOptions) (HandlerStartOperationResult[any], error) {
	op, err := r.resolve(service, operation)
	if err != nil {
		return nil, err
	}
	ctx = withDynamicHandler(ctx, op)
	var value any
	handler, err := r.wrapHandler(ctx, &rootOperationHandler{h: op})
	if err != nil {
		return nil, err
	}
	if _, ok := op.(*dynamicOperation); ok {
		value = input
	} else {
		m, _ := reflect.TypeOf(op).MethodByName("Start")
		iptr := reflect.New(m.Type.In(2)).Interface()
		if err := input.Consume(iptr); err != nil {
			return nil, err
		}
		value = reflect.ValueOf(iptr).Elem().Interface()
	}
	return handler.Start(ctx, value, options)
}

type rootOperationHandler struct {
	UnimplementedOperation[any, any]
	h RegisterableOperation
}

func (r *rootOperationHandler) Cancel(ctx context.Context, token string, options CancelOperationOptions) error {
	// NOTE: We could avoid reflection here if we put the Cancel method on RegisterableOperation but it doesn't seem
	// worth it since we need reflection for the generic methods.
	m, _ := reflect.TypeOf(r.h).MethodByName("Cancel")
	values := m.Func.Call([]reflect.Value{reflect.ValueOf(r.h), reflect.ValueOf(ctx), reflect.ValueOf(token), reflect.ValueOf(options)})
	if values[0].IsNil() {
		return nil
	}
	return values[0].Interface().(error)
}

func (r *rootOperationHandler) Start(ctx context.Context, input any, options StartOperationOptions) (HandlerStartOperationResult[any], error) {
	m, _ := reflect.TypeOf(r.h).MethodByName("Start")
	values := m.Func.Call([]reflect.Value{reflect.ValueOf(r.h), reflect.ValueOf(ctx), reflect.ValueOf(input), reflect.ValueOf(options)})
	if !values[1].IsNil() {
		return nil, values[1].Interface().(error)
	}
	ret := values[0].Interface()
	return ret.(HandlerStartOperationResult[any]), nil
}
