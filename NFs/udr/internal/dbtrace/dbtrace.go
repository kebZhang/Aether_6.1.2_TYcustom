// SPDX-License-Identifier: Apache-2.0

// Package dbtrace [logON 1130] writes one DB_log line per MongoDB operation of
// the UDR (Modify_PLAN/Log_PLAN_1125.md §4). Wrap puts a decorator around the
// client that producer.DBInterface runs on; setCommonDBClient/setAuthDBClient
// wrap it INSIDE the read cache (newCachedDBClient(dbtrace.Wrap(mClient))), so
// only operations that reach MongoDB are logged, cache hits are not.
//
// DB repeats producer.DBInterface method for method. It cannot simply use that
// type: producer imports this package, so importing producer back would be an
// import cycle. Go interfaces match by method set, so Wrap takes the
// *mongoapi.MongoClient directly and its result is assignable to
// producer.DBInterface; if DBInterface ever gains a method, that assignment
// stops compiling instead of the method silently going unlogged.
//
// With accesslog.Enabled false Wrap returns inner itself: no wrapper at all.
package dbtrace

import (
	"context"
	"time"

	"github.com/omec-project/udr/internal/accesslog"
	"github.com/omec-project/util/mongoapi"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// DB has exactly the methods of producer.DBInterface (producer/db_adapter.go).
type DB interface {
	RestfulAPIGetOne(collName string, filter bson.M) (map[string]interface{}, error)
	RestfulAPIGetMany(collName string, filter bson.M) ([]map[string]interface{}, error)
	RestfulAPIPutOneTimeout(collName string, filter bson.M, putData map[string]interface{}, timeout int32, timeField string) bool
	RestfulAPIPutOne(collName string, filter bson.M, putData map[string]interface{}) (bool, error)
	RestfulAPIPutOneNotUpdate(collName string, filter bson.M, putData map[string]interface{}) (bool, error)
	RestfulAPIPutMany(collName string, filterArray []bson.M, putDataArray []map[string]interface{}) error
	RestfulAPIDeleteOne(collName string, filter bson.M) error
	RestfulAPIDeleteMany(collName string, filter bson.M) error
	RestfulAPIMergePatch(collName string, filter bson.M, patchData map[string]interface{}) error
	RestfulAPIJSONPatch(collName string, filter bson.M, patchJSON []byte) error
	RestfulAPIJSONPatchExtend(collName string, filter bson.M, patchJSON []byte, dataName string) error
	RestfulAPIPost(collName string, filter bson.M, postData map[string]interface{}) (bool, error)
	RestfulAPIPostMany(collName string, filter bson.M, postDataArray []interface{}) error
	EnsureIndex(ctx context.Context, collName string, spec mongoapi.IndexSpec) error
}

// Wrap returns inner itself when logging is off.
func Wrap(inner DB) DB {
	if !accesslog.Enabled {
		return inner
	}
	return &tracedDB{inner: inner}
}

// mongoTarget is the "mongo" field, fixed as in Free5gc-TYcustom. The auth DB
// holds only the authenticationSubscription collection, so "resource" already
// tells the two databases apart.
const mongoTarget = "mongodb"

// ueIDKeys are the filter keys, in priority order, that name the UE (the
// Free5gc-TYcustom list; Aether's UDR uses "ueId").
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

func (t *tracedDB) RestfulAPIPutOneTimeout(collName string, filter bson.M, putData map[string]interface{}, timeout int32, timeField string) bool {
	start := time.Now()
	ok := t.inner.RestfulAPIPutOneTimeout(collName, filter, putData, timeout, timeField)
	logDB(collName, "PutOneTimeout", filter, start)
	return ok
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

func (t *tracedDB) RestfulAPIPostMany(collName string, filter bson.M, postDataArray []interface{}) error {
	start := time.Now()
	err := t.inner.RestfulAPIPostMany(collName, filter, postDataArray)
	logDB(collName, "PostMany", filter, start)
	return err
}

// EnsureIndex runs only at startup; it is passed through without a line.
func (t *tracedDB) EnsureIndex(ctx context.Context, collName string, spec mongoapi.IndexSpec) error {
	return t.inner.EnsureIndex(ctx, collName, spec)
}
