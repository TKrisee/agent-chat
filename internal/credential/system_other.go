//go:build (!darwin && !windows && !linux) || (darwin && !cgo)

package credential

import "context"

type unavailableSystem struct{}

func NewSystem() System { return unavailableSystem{} }

func (unavailableSystem) EndStartup() {}
func (unavailableSystem) Get(context.Context, string) ([]byte, error) {
	return nil, ErrUnavailable
}
func (unavailableSystem) Put(context.Context, string, []byte) error { return ErrUnavailable }
func (unavailableSystem) Delete(context.Context, string) error      { return ErrUnavailable }
