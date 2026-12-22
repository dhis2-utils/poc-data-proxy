package tracker

import (
	"cmp"

	"github.com/dhis2/facility-hub/internal/store"
)

// Restore is the hub's copy of an object a save made, for a save put back from the USB
// stick: as Import made it when the save was taken, without its checks, which it passed
// then. old is the copy an earlier such save made, nil when this save created the
// object. It returns nil when the save alone does not say where the object belongs (the
// event of an enrollment whose person is unknown): a pull brings it once it is pushed.
func (im *Importer) Restore(it *Item, old *Obj, get func(uid string) *Obj) *Obj {
	o := im.newObj(it, old)
	if old != nil {
		o.TE, o.Enrollment, o.Program, o.Stage, o.TET = old.TE, old.Enrollment, old.Program, old.Stage, old.TET
		return o
	}
	cat := im.V.Catalog
	switch it.Kind {
	case store.KindTrackedEntity:
		o.TET = Str(it.Data, "trackedEntityType")
		return o
	case store.KindEnrollment:
		o.TE, o.Program = it.TE, Str(it.Data, "program")
	case store.KindEvent:
		o.Stage = Str(it.Data, "programStage")
		o.Program = cat.StageProgram[o.Stage]
		if pm := cat.Programs[o.Program]; pm == nil {
			return nil
		} else if pm.Event {
			delete(o.Data, "enrollment")
			delete(o.Data, "trackedEntity")
			break
		}
		o.Enrollment, o.TE = it.Enrollment, it.TE
		if e := get(o.Enrollment); e != nil {
			o.TE = e.TE
		}
		if o.TE == "" {
			return nil
		}
		o.Data["enrollment"], o.Data["trackedEntity"] = o.Enrollment, o.TE
	default:
		return o // a relationship: its ends are in the payload
	}
	o.Data["program"] = o.Program
	o.Data["status"] = cmp.Or(Str(o.Data, "status"), "ACTIVE")
	return o
}
