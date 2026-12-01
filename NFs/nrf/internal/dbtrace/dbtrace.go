// SPDX-License-Identifier: Apache-2.0

// Package dbtrace [logON 1130] writes one DB_log line per MongoDB operation of
// the NRF (Modify_PLAN/Log_PLAN_1125.md §4). dbadapter.ConnectToDBClient sets
// the global dbadapter.DBClient to Wrap(wrapped); the startup index setup keeps
// using the unwrapped client and is not logged.
//
// DB repeats dbadapter.DBInterface method for method. It cannot simply use that
// type: dbadapter imports this package, so importing dbadapter back would be an
// import cycle. Go interfaces match by method set, so Wrap takes the
// *dbadapter.MongoDBClient directly and its result is assignable to
// dbadapter.DBInterface; if DBInterface ever gains a method, that assignment
// stops compiling instead of the method silently going unlogged.
//
// With accesslog.Enabled false Wrap returns inner itself: no wrapper at all.
package dbtrace

import (
	"time"

	"github.com/omec-project/nrf/internal/accesslog"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// DB has exactly the methods of dbadapter.DBInterface (dbadapter/dbadapter.go).
type DB interface {
	RestfulAPIGetOne(collName string, filter bson.M) (map[string]interface{}, error)
	RestfulAPIGetMany(collName string, filter bson.M) ([]map[string]interface{}, error)
	RestfulAPIPutOne(collName string, filter bson.M, putData map[string]interface{}) (bool, error)
	RestfulAPIPutOneNotUpdate(collName string, filter bson.M, putData map[string]interface{}) (bool, error)
	RestfulAPIDeleteOne(collName string, filter bson.M) error
	RestfulAPIDeleteMany(collName string, filter bson.M) error
	RestfulAPIMergePatch(collName string, filter bson.M, patchData map[string]interface{}) error
	RestfulAPIJSONPatch(collName string, filter bson.M, patchJSON []byte) error
	RestfulAPIJSONPatchExtend(collName string, filter bson.M, patchJSON []byte, dataName string) error
	RestfulAPIPost(collName string, filter bson.M, postData map[string]interface{}) (bool, error)
	RestfulAPIPutMany(collName string, filterArray []bson.M, putDataArray []map[string]interface{}) error
	RestfulAPIReplaceIfUnchanged(collName string, filter bson.M, expectedCurrent, putData map[string]interface{}) (bool, error)
}

// Wrap returns inner itself when logging is off.
func Wrap(inner DB) DB {
	if !accesslog.Enabled {
		return inner
	}
	return &tracedDB{inner: inner}
}

// mongoTarget is the "mongo" field, fixed as in Free5gc-TYcustom.
const mongoTarget = "mongodb"

// ueIDKeys are the filter keys, in priority order, that name the UE (the
// Free5gc-TYcustom list). NRF filters by nfInstanceId and the like, so ue_id
// is normally empty here.
var ueIDKeys = []string{
	"ueId", "ueid", "supi", "Supi", "SUPI",
	"gpsi", "Gpsi", "pei", "servingPlmnId",
	"subscriptionId", "ipv4Addr", "imsi",
}

func ueIDFromFilter(filter bson.M) string {
	for _, k := range ueIDKeys {
		if v, ok := filter[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func logDB(collName, operation string, filter bson.M, start time.Time) {
	accesslog.LogDB(mongoTarget, collName, operation, ueIDFromFilter(filter), start, time.Now())
}

type tracedDB struct {
	inner DB
}

func (t *tracedDB) RestfulAPIGetOne(collName string, filter bson.M) (map[string]interface{}, error) {
	start := time.Now()
	res, err := t.inner.RestfulAPIGetOne(collName, filter)
	logDB(collName, "GetOne", filter, start)
	return res, err
}

func (t *tracedDB) RestfulAPIGetMany(collName string, filter bson.M) ([]map[string]interface{}, error) {
	start := time.Now()
	res, err := t.inner.RestfulAPIGetMany(collName, filter)
	logDB(collName, "GetMany", filter, start)
	return res, err
}

func (t *tracedDB) RestfulAPIPutOne(collName string, filter bson.M, putData map[string]interface{}) (bool, error) {
	start := time.Now()
	existed, err := t.inner.RestfulAPIPutOne(collName, filter, putData)
	logDB(collName, "PutOne", filter, start)
	return existed, err
}

func (t *tracedDB) RestfulAPIPutOneNotUpdate(collName string, filter bson.M, putData map[string]interface{}) (bool, error) {
	start := time.Now()
	existed, err := t.inner.RestfulAPIPutOneNotUpdate(collName, filter, putData)
	logDB(collName, "PutOneNotUpdate", filter, start)
	return existed, err
}

func (t *tracedDB) RestfulAPIDeleteOne(collName string, filter bson.M) error {
	start := time.Now()
	err := t.inner.RestfulAPIDeleteOne(collName, filter)
	logDB(collName, "DeleteOne", filter, start)
	return err
}

func (t *tracedDB) RestfulAPIDeleteMany(collName string, filter bson.M) error {
	start := time.Now()
	err := t.inner.RestfulAPIDeleteMany(collName, filter)
	logDB(collName, "DeleteMany", filter, start)
	return err
}

func (t *tracedDB) RestfulAPIMergePatch(collName string, filter bson.M, patchData map[string]interface{}) error {
	start := time.Now()
	err := t.inner.RestfulAPIMergePatch(collName, filter, patchData)
	logDB(collName, "MergePatch", filter, start)
	return err
}

func (t *tracedDB) RestfulAPIJSONPatch(collName string, filter bson.M, patchJSON []byte) error {
	start := time.Now()
	err := t.inner.RestfulAPIJSONPatch(collName, filter, patchJSON)
	logDB(collName, "JSONPatch", filter, start)
	return err
}

func (t *tracedDB) RestfulAPIJSONPatchExtend(collName string, filter bson.M, patchJSON []byte, dataName string) error {
	start := time.Now()
	err := t.inner.RestfulAPIJSONPatchExtend(collName, filter, patchJSON, dataName)
	logDB(collName, "JSONPatchExtend", filter, start)
	return err
}

func (t *tracedDB) RestfulAPIPost(collName string, filter bson.M, postData map[string]interface{}) (bool, error) {
	start := time.Now()
	existed, err := t.inner.RestfulAPIPost(collName, filter, postData)
	logDB(collName, "Post", filter, start)
	return existed, err
}

// RestfulAPIPutMany logs one line for the whole batch; ue_id comes from the
// first filter.
func (t *tracedDB) RestfulAPIPutMany(collName string, filterArray []bson.M, putDataArray []map[string]interface{}) error {
	start := time.Now()
	err := t.inner.RestfulAPIPutMany(collName, filterArray, putDataArray)
	var first bson.M
	if len(filterArray) > 0 {
		first = filterArray[0]
	}
	logDB(collName, "PutMany", first, start)
	return err
}

func (t *tracedDB) RestfulAPIReplaceIfUnchanged(collName string, filter bson.M, expectedCurrent, putData map[string]interface{}) (bool, error) {
	start := time.Now()
	replaced, err := t.inner.RestfulAPIReplaceIfUnchanged(collName, filter, expectedCurrent, putData)
	logDB(collName, "ReplaceIfUnchanged", filter, start)
	return replaced, err
}
