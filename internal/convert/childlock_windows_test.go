package convert

import "errors"

func childLocksTheDatabases(string) error {
	return errors.New("the lock of the old engine is made on unix only")
}
