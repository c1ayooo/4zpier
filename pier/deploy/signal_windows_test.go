//go:build windows

package deploy

import "errors"

// processAlive is not available on Windows: the nohup manager runs sh.
func processAlive(pid int) error { return errors.New("不支持") }
