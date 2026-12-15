/*
 * Copyright 2026 Baidu, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License"); you may not use this file
 * except in compliance with the License. You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software distributed under the
 * License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND,
 * either express or implied. See the License for the specific language governing permissions
 * and limitations under the License.
 */

// objectset.go - the ObjectSet APIs definition supported by the BOS service

package api

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/baidubce/bce-sdk-go/bce"
	"github.com/baidubce/bce-sdk-go/http"
)

const objectSetNameParam = "ObjectSetName"

// newObjectSetRequest builds a bucket level request with the given sub-resource and
// optional ObjectSetName query parameter.
func newObjectSetRequest(bucket, method, subResource, objectSetName string) *BosRequest {
	req := &BosRequest{}
	req.SetUri(getBucketUri(bucket))
	req.SetMethod(method)
	req.SetParam(subResource, "")
	if len(objectSetName) != 0 {
		req.SetParam(objectSetNameParam, objectSetName)
	}
	req.SetBucket(bucket)
	return req
}

// sendObjectSetRequest sets the optional json body, handles options, sends the request
// and checks the service error. A nil body means the request has no body.
// The caller is responsible for closing or parsing the response body.
func sendObjectSetRequest(cli bce.Client, req *BosRequest, body interface{}, ctx *BosContext,
	options []Option) (*BosResponse, error) {
	if body != nil {
		bodyBytes, err := json.Marshal(body)
		if err != nil {
			return nil, bce.NewBceClientError(fmt.Sprintf("marshal request body failed: %s", err))
		}
		reqBody, err := bce.NewBodyFromBytes(bodyBytes)
		if err != nil {
			return nil, err
		}
		req.SetBody(reqBody)
	}
	if ctx == nil {
		ctx = newDefaultBosContext()
	}
	// handle options to set the header/params of request
	if err := handleOptions(req, options); err != nil {
		return nil, bce.NewBceClientError(fmt.Sprintf("Handle options occur error: %s", err))
	}
	resp := &BosResponse{}
	if err := SendRequest(cli, req, resp, ctx); err != nil {
		return nil, err
	}
	if resp.IsFail() {
		return nil, resp.ServiceError()
	}
	return resp, nil
}

func checkObjectSetName(objectSetName string) error {
	if len(objectSetName) == 0 {
		return bce.NewBceClientError("objectSetName should not be empty")
	}
	return nil
}

// encodeObjectSetTagsQuery joins tags as "k1=v1&k2=v2", the whole string is then
// url-encoded as the value of the "tags" query parameter
func encodeObjectSetTagsQuery(tags []ObjectSetTag) string {
	items := make([]string, 0, len(tags))
	for _, tag := range tags {
		items = append(items, tag.Key+"="+tag.Value)
	}
	return strings.Join(items, "&")
}

// PutBucketObjectSetConfiguration - set or update the ObjectSet configuration of the bucket
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - args: the ObjectSet configuration, PathLevel is required
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - error: nil if success otherwise the specific error
func PutBucketObjectSetConfiguration(cli bce.Client, bucket string, args *BucketObjectSetConfigurationArgs,
	ctx *BosContext, options ...Option) error {
	if args == nil {
		return bce.NewBceClientError("objectset configuration should not be nil")
	}
	req := newObjectSetRequest(bucket, http.PUT, "objectsetconfiguration", "")
	resp, err := sendObjectSetRequest(cli, req, args, ctx, options)
	if err != nil {
		return err
	}
	defer func() { resp.Body().Close() }()
	return nil
}

// GetBucketObjectSetConfiguration - get the ObjectSet configuration of the bucket
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - *BucketObjectSetConfigurationResult: the ObjectSet configuration
//   - error: nil if success otherwise the specific error
func GetBucketObjectSetConfiguration(cli bce.Client, bucket string, ctx *BosContext,
	options ...Option) (*BucketObjectSetConfigurationResult, error) {
	req := newObjectSetRequest(bucket, http.GET, "objectsetconfiguration", "")
	resp, err := sendObjectSetRequest(cli, req, nil, ctx, options)
	if err != nil {
		return nil, err
	}
	result := &BucketObjectSetConfigurationResult{}
	retrieveResponseFields(result, resp)
	if err := resp.ParseJsonBody(result); err != nil {
		return nil, err
	}
	return result, nil
}

// PutObjectSet - create an ObjectSet in the bucket
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - objectSetName: the ObjectSet name, its level must match the bucket pathLevel
//   - args: the optional arguments(tags), nil means no request body
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - error: nil if success otherwise the specific error
func PutObjectSet(cli bce.Client, bucket, objectSetName string, args *PutObjectSetArgs,
	ctx *BosContext, options ...Option) error {
	if err := checkObjectSetName(objectSetName); err != nil {
		return err
	}
	req := newObjectSetRequest(bucket, http.PUT, "objectset", objectSetName)
	// avoid passing a typed nil pointer as a non-nil interface
	var body interface{}
	if args != nil {
		body = args
	}
	resp, err := sendObjectSetRequest(cli, req, body, ctx, options)
	if err != nil {
		return err
	}
	defer func() { resp.Body().Close() }()
	return nil
}

// GetObjectSet - get the basic information of the given ObjectSet
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - objectSetName: the ObjectSet name
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - *GetObjectSetResult: the ObjectSet information
//   - error: nil if success otherwise the specific error
func GetObjectSet(cli bce.Client, bucket, objectSetName string, ctx *BosContext,
	options ...Option) (*GetObjectSetResult, error) {
	if err := checkObjectSetName(objectSetName); err != nil {
		return nil, err
	}
	req := newObjectSetRequest(bucket, http.GET, "objectset", objectSetName)
	resp, err := sendObjectSetRequest(cli, req, nil, ctx, options)
	if err != nil {
		return nil, err
	}
	result := &GetObjectSetResult{}
	retrieveResponseFields(result, resp)
	if err := resp.ParseJsonBody(result); err != nil {
		return nil, err
	}
	return result, nil
}

// DeleteObjectSet - delete the metadata of the given ObjectSet, objects in it are not deleted
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - objectSetName: the ObjectSet name
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - error: nil if success otherwise the specific error
func DeleteObjectSet(cli bce.Client, bucket, objectSetName string, ctx *BosContext,
	options ...Option) error {
	if err := checkObjectSetName(objectSetName); err != nil {
		return err
	}
	req := newObjectSetRequest(bucket, http.DELETE, "objectset", objectSetName)
	resp, err := sendObjectSetRequest(cli, req, nil, ctx, options)
	if err != nil {
		return err
	}
	defer func() { resp.Body().Close() }()
	return nil
}

// ListObjectSet - list the ObjectSets of the bucket
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - args: the optional arguments(prefix/marker/max-keys/tags), nil means no filter
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - *ListObjectSetResult: the ObjectSet list
//   - error: nil if success otherwise the specific error
func ListObjectSet(cli bce.Client, bucket string, args *ListObjectSetArgs, ctx *BosContext,
	options ...Option) (*ListObjectSetResult, error) {
	req := newObjectSetRequest(bucket, http.GET, "objectsets", "")
	if args != nil {
		if len(args.Prefix) != 0 {
			req.SetParam("prefix", args.Prefix)
		}
		if len(args.Marker) != 0 {
			req.SetParam("marker", args.Marker)
		}
		if args.MaxKeys > 0 {
			req.SetParam("max-keys", strconv.Itoa(args.MaxKeys))
		}
		if len(args.Tags) != 0 {
			req.SetParam("tags", encodeObjectSetTagsQuery(args.Tags))
		}
	}
	resp, err := sendObjectSetRequest(cli, req, nil, ctx, options)
	if err != nil {
		return nil, err
	}
	result := &ListObjectSetResult{}
	retrieveResponseFields(result, resp)
	if err := resp.ParseJsonBody(result); err != nil {
		return nil, err
	}
	return result, nil
}

// GetObjectSetStorage - get the storage usage and object count of the given ObjectSet
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - objectSetName: the ObjectSet name
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - *GetObjectSetStorageResult: the storage statistics grouped by storage class
//   - error: nil if success otherwise the specific error
func GetObjectSetStorage(cli bce.Client, bucket, objectSetName string, ctx *BosContext,
	options ...Option) (*GetObjectSetStorageResult, error) {
	if err := checkObjectSetName(objectSetName); err != nil {
		return nil, err
	}
	req := newObjectSetRequest(bucket, http.GET, "objectsetstorage", objectSetName)
	resp, err := sendObjectSetRequest(cli, req, nil, ctx, options)
	if err != nil {
		return nil, err
	}
	result := &GetObjectSetStorageResult{}
	retrieveResponseFields(result, resp)
	if err := resp.ParseJsonBody(result); err != nil {
		return nil, err
	}
	return result, nil
}

// PutObjectSetQuota - set the quota of the given ObjectSet
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - objectSetName: the ObjectSet name
//   - args: the quota, 0 means unlimited
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - error: nil if success otherwise the specific error
func PutObjectSetQuota(cli bce.Client, bucket, objectSetName string, args *ObjectSetQuotaArgs,
	ctx *BosContext, options ...Option) error {
	if err := checkObjectSetName(objectSetName); err != nil {
		return err
	}
	if args == nil {
		return bce.NewBceClientError("objectset quota should not be nil")
	}
	req := newObjectSetRequest(bucket, http.PUT, "objectsetquota", objectSetName)
	resp, err := sendObjectSetRequest(cli, req, args, ctx, options)
	if err != nil {
		return err
	}
	defer func() { resp.Body().Close() }()
	return nil
}

// GetObjectSetQuota - get the quota of the given ObjectSet
//
// PARAMS:
//   - cli: the client agent which can perform sending request
//   - bucket: the bucket name
//   - objectSetName: the ObjectSet name
//   - ctx: the context to control the request
//   - options: the function set to set HTTP headers/params
//
// RETURNS:
//   - *ObjectSetQuotaResult: the ObjectSet quota
//   - error: nil if success otherwise the specific error
func GetObjectSetQuota(cli bce.Client, bucket, objectSetName string, ctx *BosContext,
	options ...Option) (*ObjectSetQuotaResult, error) {
	if err := checkObjectSetName(objectSetName); err != nil {
		return nil, err
	}
	req := newObjectSetRequest(bucket, http.GET, "objectsetquota", objectSetName)
	resp, err := sendObjectSetRequest(cli, req, nil, ctx, options)
	if err != nil {
		return nil, err
	}
	result := &ObjectSetQuotaResult{}
	retrieveResponseFields(result, resp)
	if err := resp.ParseJsonBody(result); err != nil {
		return nil, err
	}
	return result, nil
}
