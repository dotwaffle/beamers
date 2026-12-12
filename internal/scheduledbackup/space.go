package scheduledbackup

import (
	"errors"
	"fmt"
	"math/bits"
)

// errSpace means a filesystem has less free space than a run needs.
var errSpace = errors.New("not enough free disk space for the scheduled Backup")

// spaceRules are the reserve R that the live database keeps and the block
// size of destination writes.
type spaceRules struct {
	reserve uint64
	block   uint64
}

// spaceEstimate is the input of the check before the snapshot: the live
// database and its write-ahead log (D), and the Attachments (A).
type spaceEstimate struct {
	databaseBytes    uint64
	attachmentsBytes uint64
	dataFree         uint64
	destinationFree  uint64
	sameDevice       bool
}

func checkedSum(values ...uint64) (uint64, error) {
	var total uint64
	for _, value := range values {
		sum, carry := bits.Add64(total, value, 0)
		if carry != 0 {
			return 0, errors.New("the scheduled Backup space estimate overflows")
		}
		total = sum
	}
	return total, nil
}

func checkedProduct(value, factor uint64) (uint64, error) {
	high, low := bits.Mul64(value, factor)
	if high != 0 {
		return 0, errors.New("the scheduled Backup space estimate overflows")
	}
	return low, nil
}

// checkBeforeSnapshot is the estimate before the snapshot. The staging of
// the data filesystem can use 4*D at its peak: the snapshot, the working
// image of the sanitizer, and its write-ahead log at up to two images. The
// destination needs D + A + one block. A shared filesystem needs the sum,
// with the reserve once.
func (rules spaceRules) checkBeforeSnapshot(estimate spaceEstimate) error {
	staging, err := checkedProduct(estimate.databaseBytes, 4)
	if err != nil {
		return err
	}
	dataNeed, err := checkedSum(rules.reserve, staging)
	if err != nil {
		return err
	}
	destinationNeed, err := checkedSum(estimate.databaseBytes, estimate.attachmentsBytes, rules.block)
	if err != nil {
		return err
	}
	if estimate.sameDevice {
		need, sumErr := checkedSum(dataNeed, destinationNeed)
		if sumErr != nil {
			return sumErr
		}
		return requireFree("the shared filesystem", estimate.dataFree, need)
	}
	return errors.Join(
		requireFree("the data filesystem", estimate.dataFree, dataNeed),
		requireFree("the Backup filesystem", estimate.destinationFree, destinationNeed),
	)
}

// checkBeforeWrite is the floor before each step and each block of
// destination writes. remaining is the number of bytes still to write.
func (rules spaceRules) checkBeforeWrite(dataFree, destinationFree, remaining uint64, sameDevice bool) error {
	if sameDevice {
		need, err := checkedSum(rules.reserve, max(remaining, rules.block))
		if err != nil {
			return err
		}
		return requireFree("the shared filesystem", destinationFree, need)
	}
	dataNeed, err := checkedSum(rules.reserve, rules.block)
	if err != nil {
		return err
	}
	return errors.Join(
		requireFree("the data filesystem", dataFree, dataNeed),
		requireFree("the Backup filesystem", destinationFree, remaining),
	)
}

func requireFree(name string, free, need uint64) error {
	if free < need {
		return fmt.Errorf("%w: %s has %d bytes free, %d bytes required", errSpace, name, free, need)
	}
	return nil
}
