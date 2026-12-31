package xray

import (
	"errors"
	"sync"

	"github.com/xtls/xray-core/app/observatory"
	"github.com/xtls/xray-core/app/observatory/burst"
	"github.com/xtls/xray-core/app/router"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
)

// Use the native observer to preserve its sampling, statistics and routing policy.
type burstRunner interface {
	observatory.BurstObservatory
	common.Runnable
}

// The 1.5 runtime constructs the router with its observer. Delay construction of
// both until the readiness gate can be installed, before starting any listeners.
func takeBurst(config *core.Config) (*burst.Config, *router.Config, error) {
	var b *burst.Config
	var r *router.Config
	burstType, routeType := serial.GetMessageType(&burst.Config{}), serial.GetMessageType(&router.Config{})
	var keep []*serial.TypedMessage
	for _, a := range config.App {
		switch a.Type {
		case burstType, routeType:
			v, err := a.GetInstance()
			if err != nil {
				return nil, nil, err
			}
			switch cfg := v.(type) {
			case *burst.Config:
				if b != nil {
					return nil, nil, errors.New("duplicate burst observer")
				}
				b = cfg
			case *router.Config:
				if r != nil {
					return nil, nil, errors.New("duplicate router")
				}
				r = cfg
			}
		default:
			keep = append(keep, a)
		}
	}
	if b != nil {
		config.App = keep
	}
	return b, r, nil
}

func newInstance(config *core.Config, deferProbes bool) (*core.Instance, error) {
	if !deferProbes {
		return core.New(config)
	}
	b, r, err := takeBurst(config)
	if err != nil {
		return nil, err
	}
	s, err := core.New(config)
	if err != nil || b == nil {
		return s, err
	}
	if s.Dispatcher == nil || s.Observatory != nil {
		s.Close()
		return nil, errors.New("deferred probes require a dispatcher and a single observer")
	}
	observer := &deferredObservatory{burstRunner: burst.New(s.Ctx, b, s.Outbound, s.Dispatcher)}
	s.Observatory = observer
	s.AddComponents(observer)
	if r != nil {
		if err = s.Router.Init(s.Ctx, r, s.DNS, s.Outbound, observer); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

type deferredObservatory struct {
	burstRunner
	mu      sync.Mutex
	started bool
	ready   bool
	closed  bool
}

var _ observatory.BurstObservatory = (*deferredObservatory)(nil)

// Called by core.Instance.Start. No probes or wait goroutines are started here.
func (o *deferredObservatory) Start() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return errors.New("deferred observatory is closed")
	}
	o.started = true
	return nil
}

func (o *deferredObservatory) startProbes() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || !o.started {
		return errors.New("deferred observatory is not running")
	}
	if o.ready {
		return nil
	}
	if err := o.burstRunner.Start(); err != nil {
		return err
	}
	o.ready = true
	return nil
}

// A forced recheck must not bypass startup readiness either. The normal first
// sweep includes every selected member when startProbes releases the scheduler.
func (o *deferredObservatory) Check(tags []string) {
	o.mu.Lock()
	ready := o.ready && !o.closed
	o.mu.Unlock()
	if ready {
		o.burstRunner.Check(tags)
	}
}

func (o *deferredObservatory) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	o.closed = true
	return o.burstRunner.Close()
}

// No-op for configurations without a deferred burst observer.
func StartDeferredObservatory(instance *core.Instance) error {
	if observer, ok := instance.Observatory.(*deferredObservatory); ok {
		return observer.startProbes()
	}
	return nil
}
