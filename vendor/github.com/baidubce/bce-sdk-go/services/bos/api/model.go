/*
 * Copyright 2017 Baidu, Inc.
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

// model.go - definitions of the request arguments and results data structure model

package api

import (
	"context"
	"io"
	"time"
)

type OwnerType struct {
	Id          string `json:"id"`
	DisplayName string `json:"displayName"`
}

type BucketSummaryType struct {
	Name            string `json:"name"`
	Location        string `json:"location"`
	CreationDate    string `json:"creationDate"`
	LccLocation     string `json:"lccLocation,omitempty"`
	EnableDedicated bool   `json:"enableDedicated,omitempty"`
	EnableMultiAz   bool   `json:"enableMultiAz,omitempty"`
}

// ListBucketsResult defines the result structure of ListBuckets api.
type ListBucketsResult struct {
	ResponseCommon `json:"-"`
	Owner          OwnerType           `json:"owner"`
	Buckets        []BucketSummaryType `json:"buckets"`
}

// ListObjectsArgs defines the optional arguments for ListObjects api.
type ListObjectsArgs struct {
	Delimiter       string `json:"delimiter"`
	Marker          string `json:"marker"`
	MaxKeys         int    `json:"maxKeys"`
	Prefix          string `json:"prefix"`
	VersionIdMarker string `json:"versionIdMarker,omitempty"`
}

type ObjectSummaryType struct {
	Key          string    `json:"key"`
	LastModified string    `json:"lastModified"`
	ETag         string    `json:"eTag"`
	Size         int       `json:"size"`
	StorageClass string    `json:"storageClass"`
	Type         string    `json:"type,omitempty"`
	Owner        OwnerType `json:"owner"`
	VersionId    string    `json:"versionId,omitempty"`
	IsLatest     bool      `json:"isLatest,omitempty"`
	DeleteMarker bool      `json:"deleteMarker,omitempty"`
}

type PrefixType struct {
	Prefix string `json:"prefix"`
}

type PutBucketArgs struct {
	TagList         string `json:"-"`
	EnableMultiAz   bool   `json:"enableMultiAz"`
	LccLocation     string `json:"lccLocation,omitempty"`
	EnableDedicated bool   `json:"enableDedicated,omitempty"`
	MetaType        string `json:"metaType,omitempty"`
}

// ListObjectsResult defines the result structure of ListObjects api.
type ListObjectsResult struct {
	ResponseCommon      `json:"-"`
	Name                string              `json:"name"`
	Prefix              string              `json:"prefix"`
	Delimiter           string              `json:"delimiter"`
	Marker              string              `json:"marker"`
	NextMarker          string              `json:"nextMarker,omitempty"`
	NextVersionidMarker string              `json:"nextVersionidMarker,omitempty"`
	MaxKeys             int                 `json:"maxKeys"`
	IsTruncated         bool                `json:"isTruncated"`
	Contents            []ObjectSummaryType `json:"contents"`
	CommonPrefixes      []PrefixType        `json:"commonPrefixes"`
}

type LocationType struct {
	LocationConstraint string `json:"locationConstraint"`
}

// AclOwnerType defines the owner struct in ACL setting
type AclOwnerType struct {
	Id string `json:"id"`
}

// GranteeType defines the grantee struct in ACL setting
type GranteeType struct {
	Id string `json:"id"`
}

type AclRefererType struct {
	StringLike   []string `json:"stringLike,omitempty"`
	StringEquals []string `json:"stringEquals,omitempty"`
}

type AclTimeCond struct {
	DateLessThan          string `json:"dateLessThan,omitempty"`
	DateLessThanEquals    string `json:"dateLessThanEquals,omitempty"`
	DateGreaterThan       string `json:"dateGreaterThan,omitempty"`
	DateGreaterThanEquals string `json:"dateGreaterThanEquals,omitempty"`
}

type AclUserAgentType struct {
	StringLike   []string `json:"stringLike,omitempty"`
	StringEquals []string `json:"stringEquals,omitempty"`
}

type AclCondType struct {
	IpAddress       []string         `json:"ipAddress,omitempty"`
	NotIpAddress    []string         `json:"notIpAddress,omitempty"`
	Referer         AclRefererType   `json:"referer,omitempty"`
	SecureTransport bool             `json:"secureTransport,omitempty"`
	CurrentTime     AclTimeCond      `json:"currentTime,omitempty"`
	UserAgent       AclUserAgentType `json:"userAgent,omitempty"`
	VpcId           []string         `json:"vpcId,omitempty"`
}

// GrantType defines the grant struct in ACL setting
type GrantType struct {
	Grantee     []GranteeType `json:"grantee"`
	Permission  []string      `json:"permission"`
	Resource    []string      `json:"resource,omitempty"`
	NotResource []string      `json:"notResource,omitempty"`
	Condition   AclCondType   `json:"condition,omitempty"`
	Effect      string        `json:"effect,omitempty"`
}

// PutBucketAclArgs defines the input args structure for putting bucket acl.
type PutBucketAclArgs struct {
	AccessControlList []GrantType `json:"accessControlList"`
}

// GetBucketAclResult defines the result structure of getting bucket acl.
type GetBucketAclResult struct {
	ResponseCommon    `json:"-"`
	AccessControlList []GrantType  `json:"accessControlList"`
	Owner             AclOwnerType `json:"owner"`
}

// PutBucketLoggingArgs defines the input args structure for putting bucket logging.
type PutBucketLoggingArgs struct {
	TargetBucket string `json:"targetBucket"`
	TargetPrefix string `json:"targetPrefix"`
}

// GetBucketLoggingResult defines the result structure for getting bucket logging.
type GetBucketLoggingResult struct {
	ResponseCommon `json:"-"`
	Status         string `json:"status"`
	TargetBucket   string `json:"targetBucket,omitempty"`
	TargetPrefix   string `json:"targetPrefix,omitempty"`
}

// LifecycleConditionTimeType defines the structure of time condition
type LifecycleConditionTimeType struct {
	DateGreaterThan string `json:"dateGreaterThan"`
}

type LifecycleObjectSizeType struct {
	MinSize int64 `json:"minSize,omitempty"`
	MaxSize int64 `json:"maxSize,omitempty"`
}

// LifecycleConditionType defines the structure of condition
type LifecycleConditionType struct {
	Time       LifecycleConditionTimeType `json:"time,omitempty"`
	ObjectSize LifecycleObjectSizeType    `json:"objectSize,omitempty"`
	Tag        map[string]string          `json:"tag,omitempty"`
}

// LifecycleActionType defines the structure of lifecycle action
type LifecycleActionType struct {
	Name         string `json:"name"`
	StorageClass string `json:"storageClass,omitempty"`
}

type lifecycleNotRule struct {
	Resource string            `json:"resource,omitempty"`
	Tag      map[string]string `json:"tag,omitempty"`
}

// LifecycleRuleType defines the structure of a single lifecycle rule
type LifecycleRuleType struct {
	Id                        string                 `json:"id"`
	Status                    string                 `json:"status"`
	Resource                  []string               `json:"resource"`
	Condition                 LifecycleConditionType `json:"condition"`
	Action                    LifecycleActionType    `json:"action"`
	ExpiredObjectDeleteMarker string                 `json:"ExpiredObjectDeleteMarker,omitempty"`
	Not                       lifecycleNotRule       `json:"not,omitempty"`
}

// GetBucketLifecycleResult defines the lifecycle argument structure for putting
type PutBucketLifecycleArgs struct {
	Rule []LifecycleRuleType `json:"rule"`
}

// GetBucketLifecycleResult defines the lifecycle result structure for getting
type GetBucketLifecycleResult struct {
	ResponseCommon `json:"-"`
	Rule           []LifecycleRuleType `json:"rule"`
}

type StorageClassType struct {
	StorageClass string `json:"storageClass"`
}

// BucketReplicationDescriptor defines the description data structure
type BucketReplicationDescriptor struct {
	Bucket       string `json:"bucket,omitempty"`
	StorageClass string `json:"storageClass,omitempty"`
	Prefix       string `json:"prefix,omitempty"`
}

// BucketReplicationType defines the data structure for Put and Get of bucket replication
type BucketReplicationType struct {
	ResponseCommon     `json:"-"`
	Id                 string                       `json:"id"`
	Status             string                       `json:"status"`
	Resource           []string                     `json:"resource"`
	NotIncludeResource []string                     `json:"notIncludeResource,omitempty"`
	ReplicateDeletes   string                       `json:"replicateDeletes"`
	Destination        *BucketReplicationDescriptor `json:"destination,omitempty"`
	ReplicateHistory   *BucketReplicationDescriptor `json:"replicateHistory,omitempty"`
	CreateTime         int64                        `json:"createTime"`
	DestRegion         string                       `json:"destRegion"`
}

type PutBucketReplicationArgs BucketReplicationType
type GetBucketReplicationResult BucketReplicationType

// ListBucketReplicationResult defines output result for replication conf list
type ListBucketReplicationResult struct {
	ResponseCommon `json:"-"`
	Rules          []BucketReplicationType `json:"rules"`
}

// GetBucketReplicationProgressResult defines output result for replication process
type GetBucketReplicationProgressResult struct {
	ResponseCommon            `json:"-"`
	Status                    string  `json:"status"`
	HistoryReplicationPercent float64 `json:"historyReplicationPercent"`
	LatestReplicationTime     string  `json:"latestReplicationTime"`
}

// BucketEncryptionType defines the data structure for Put and Get of bucket encryption
type BucketEncryptionType struct {
	EncryptionAlgorithm string `json:"encryptionAlgorithm"`
}

// BucketStaticWebsiteType defines the data structure for Put and Get of bucket static website
type BucketStaticWebsiteType struct {
	ResponseCommon `json:"-"`
	Index          string `json:"index"`
	NotFound       string `json:"notFound"`
}

type PutBucketStaticWebsiteArgs BucketStaticWebsiteType
type GetBucketStaticWebsiteResult BucketStaticWebsiteType

type BucketCORSType struct {
	AllowedOrigins       []string `json:"allowedOrigins"`
	AllowedMethods       []string `json:"allowedMethods"`
	AllowedHeaders       []string `json:"allowedHeaders,omitempty"`
	AllowedExposeHeaders []string `json:"allowedExposeHeaders,omitempty"`
	MaxAgeSeconds        int64    `json:"maxAgeSeconds,omitempty"`
}

// PutBucketCorsArgs defines the request argument for bucket CORS setting
type PutBucketCorsArgs struct {
	CorsConfiguration []BucketCORSType `json:"corsConfiguration"`
}

// GetBucketCorsResult defines the data structure of getting bucket CORS result
type GetBucketCorsResult struct {
	ResponseCommon    `json:"-"`
	CorsConfiguration []BucketCORSType `json:"corsConfiguration"`
}

// CopyrightProtectionType defines the data structure for Put and Get copyright protection API
type CopyrightProtectionType struct {
	Resource []string `json:"resource"`
}

// ObjectAclType defines the data structure for Put and Get object acl API
type ObjectAclType struct {
	ResponseCommon    `json:"-"`
	AccessControlList []GrantType `json:"accessControlList"`
}

type PutObjectAclArgs ObjectAclType
type GetObjectAclResult ObjectAclType

type SSEHeaders struct {
	SSECKey              string
	SSECKeyMD5           string
	SSEKmsKeyId          string
	ServerSideEncryption string
}

// PutObjectArgs defines the optional args structure for the put object api.
type PutObjectArgs struct {
	CacheControl       string
	ContentDisposition string
	ContentMD5         string
	ContentType        string
	ContentLength      int64
	Expires            string
	UserMeta           map[string]string
	ContentSha256      string
	ContentCrc32       string
	StorageClass       string
	Process            string
	CannedAcl          string
	ObjectTagging      string
	TrafficLimit       int64
	ContentCrc32c      string
	ContentCrc32cFlag  bool
	ObjectExpires      int
	ContentEncoding    string
	ForbidOverwrite    bool
	Encryption         SSEHeaders
	ContentCrc64ECMA   string
	IfMatch            string
	IfNoneMatch        string
	// please set other header/params of http request By Option
	// alternative Options please refer to service/bos/api/option.go
}

type OptionsObjectArgs struct {
	Origin         string
	RequestMethod  string
	RequestHeaders []string
}

type OptionsObjectResult struct {
	ResponseCommon   `json:"-"`
	AllowCredentials bool
	AllowHeaders     []string
	AllowMethods     []string
	AllowOrigin      string
	ExposeHeaders    []string
	MaxAge           int
}

type PostObjectArgs struct {
	Expiration         time.Duration
	ContentLengthLower int64
	ContentLengthUpper int64
}

// CopyObjectArgs defines the optional args structure for the copy object api.
type CopyObjectArgs struct {
	ObjectMeta
	MetadataDirective string
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   string
	IfUnmodifiedSince string
	TrafficLimit      int64
	CannedAcl         string
	TaggingDirective  string
	ObjectTagging     string
	ContentCrc32c     string
	ContentCrc32cFlag bool
	ObjectExpires     int
	ContentCrc64ECMA  string
	SrcVersionId      string
	// please set other header/params of http request By Option
	// alternative Options please refer to service/bos/api/option.go
}

type MultiCopyObjectArgs struct {
	StorageClass      string
	ObjectTagging     string
	TaggingDirective  string
	ContentCrc32      string
	ContentCrc32c     string
	ContentCrc32cFlag bool
	CannedAcl         string
	GrantRead         []string
	GrantFullControl  []string
	ObjectExpires     int
	UserMeta          map[string]string
	ContentCrc64ECMA  string
}

type CallbackResult struct {
	Result string `json:"result"`
}

type PutObjectResult struct {
	Callback             CallbackResult `json:"callback"`
	ContentCrc32         string         `json:"-"`
	ContentCrc32c        string         `json:"-"`
	StorageClass         string         `json:"-"`
	VersionId            string         `json:"-"`
	ServerSideEncryption string         `json:"-"`
	ContentCrc64ECMA     string         `json:"-"`
}

type PostObjectResult struct {
	ResponseCommon `json:"-"`
	ETag           string
	ContentMD5     string
	ContentCrc32   string
}

// CopyObjectResult defines the result json structure for the copy object api.
// It does not embed ResponseCommon because it already carries a RequestId of its own,
// which the embedded field would silently shadow. See setResponseCommon in response_common.go.
type CopyObjectResult struct {
	LastModified string `json:"lastModified"`
	ETag         string `json:"eTag"`
	VersionId    string `json:"versionId"`
	Code         string `json:"code,omitempty"`
	Message      string `json:"message,omitempty"`
	RequestId    string `json:"requestId,omitempty"`
	DebugId      string `json:"-"`
	StatusCode   int    `json:"-"`
}

type ObjectMeta struct {
	CacheControl       string
	ContentDisposition string
	ContentEncoding    string
	ContentLength      int64
	ContentRange       string
	ContentType        string
	ContentMD5         string
	ContentSha256      string
	ContentCrc32       string
	Expires            string
	LastModified       string
	ETag               string
	UserMeta           map[string]string
	StorageClass       string
	NextAppendOffset   string
	ObjectType         string
	BceRestore         string
	BceObjectType      string
	VersionId          string
	ContentCrc32c      string
	ExpirationDate     string
	Encryption         SSEHeaders
	RetentionDate      string
	objectTagCount     int64
	ContentCrc64ECMA   string
	ContentLanguage    string
}

type GetObjectArgs struct {
	Params            map[string]string // responseXXX query/ bce header
	Ranges            []int64
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   string // example: Fri, 25 Dec 2025 17:11:53 GMT
	IfUnModifiedSince string // example: Fri, 25 Dec 2025 17:11:53 GMT
}

// GetObjectResult defines the result data of the get object api.
type GetObjectResult struct {
	ObjectMeta
	ResponseCommon `json:"-"`
	Body           io.ReadCloser
}

// GetObjectMetaResult defines the result data of the get object meta api.
type GetObjectMetaResult struct {
	ObjectMeta
	ResponseCommon `json:"-"`
}

// SelectObjectResult defines the result data of the select object api.
type SelectObjectResult struct {
	ResponseCommon `json:"-"`
	Body           io.ReadCloser
}

// selectObject request args
type SelectObjectArgs struct {
	SelectType    string               `json:"-"`
	SelectRequest *SelectObjectRequest `json:"selectRequest"`
}

type SelectObjectRequest struct {
	Expression          string                `json:"expression"`
	ExpressionType      string                `json:"expressionType"` // SQL
	InputSerialization  *SelectObjectInput    `json:"inputSerialization"`
	OutputSerialization *SelectObjectOutput   `json:"outputSerialization"`
	RequestProgress     *SelectObjectProgress `json:"requestProgress"`
}

type SelectObjectInput struct {
	CompressionType string            `json:"compressionType"`
	CsvParams       map[string]string `json:"csv"`
	JsonParams      map[string]string `json:"json"`
}
type SelectObjectOutput struct {
	OutputHeader bool              `json:"outputHeader"`
	CsvParams    map[string]string `json:"csv"`
	JsonParams   map[string]string `json:"json"`
}
type SelectObjectProgress struct {
	Enabled bool `json:"enabled"`
}

type Prelude struct {
	TotalLen   uint32
	HeadersLen uint32
}

// selectObject response msg
type CommonMessage struct {
	Prelude
	Headers map[string]string // message-type/content-type……
	Crc32   uint32            // crc32 of RecordsMessage
}
type RecordsMessage struct {
	CommonMessage
	Records []string // csv/json seleted data, one or more records
}
type ContinuationMessage struct {
	CommonMessage
	BytesScanned  uint64
	BytesReturned uint64
}
type EndMessage struct {
	CommonMessage
}

// FetchObjectArgs defines the optional arguments structure for the fetch object api.
type FetchObjectArgs struct {
	FetchMode            string
	StorageClass         string
	FetchCallBackAddress string
	ObjectExpires        int
	ContentEncoding      string
}

// FetchObjectResult defines the result json structure for the fetch object api.
// Its RequestId comes from the response body, so ResponseCommon is not embedded here
// either. See setResponseCommon in response_common.go.
type FetchObjectResult struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	RequestId  string `json:"requestId"`
	JobId      string `json:"jobId"`
	DebugId    string `json:"-"`
	StatusCode int    `json:"-"`
}

// AppendObjectArgs defines the optional arguments structure for appending object.
type AppendObjectArgs struct {
	Offset             int64
	CacheControl       string
	ContentDisposition string
	ContentMD5         string
	ContentType        string
	Expires            string
	UserMeta           map[string]string
	ContentSha256      string
	ContentCrc32       string
	StorageClass       string
	TrafficLimit       int64
	ContentCrc32c      string
	ContentCrc32cFlag  bool
	ObjectExpires      int
	ContentEncoding    string
	ContentCrc64ECMA   string
}

// AppendObjectResult defines the result data structure for appending object.
type AppendObjectResult struct {
	ResponseCommon   `json:"-"`
	ContentMD5       string
	NextAppendOffset int64
	ContentCrc32     string
	ETag             string
	ContentCrc32c    string
	ContentCrc64ECMA string
}

// DeleteObjectArgs defines the input args structure for a single object.
type DeleteObjectArgs struct {
	Key string `json:"key"`
	// VersionId is optional. It is only honored by buckets with versioning
	// enabled; when empty the field is omitted so the request keeps the
	// original unversioned semantics (insert a delete marker).
	VersionId string `json:"versionId,omitempty"`
}

// DeleteMultipleObjectsResult defines the input args structure for deleting multiple objects.
type DeleteMultipleObjectsArgs struct {
	Objects []DeleteObjectArgs `json:"objects"`
}

// DeleteObjectResult defines the result structure for deleting a single object.
type DeleteObjectResult struct {
	Key                   string `json:"key"`
	VersionId             string `json:"versionId,omitempty"`
	Code                  string `json:"code"`
	Message               string `json:"message"`
	DeleteMarker          bool   `json:"deleteMarker,omitempty"`
	DeleteMarkerVersionId string `json:"deleteMarkerVersionId,omitempty"`
}

// DeleteMultipleObjectsResult defines the result structure for deleting multiple objects.
type DeleteMultipleObjectsResult struct {
	ResponseCommon `json:"-"`
	Errors         []DeleteObjectResult `json:"errors"`
}

// InitiateMultipartUploadArgs defines the input arguments to initiate a multipart upload.
type InitiateMultipartUploadArgs struct {
	CacheControl       string
	ContentDisposition string
	Expires            string
	StorageClass       string
	ObjectTagging      string
	TaggingDirective   string
	CannedAcl          string
	CopySource         string
	GrantRead          []string
	GrantFullControl   []string
	ObjectExpires      int
	ContentEncoding    string
	IfMatch            string
	IfNoneMatch        string
}

// InitiateMultipartUploadResult defines the result structure to initiate a multipart upload.
type InitiateMultipartUploadResult struct {
	ResponseCommon `json:"-"`
	Bucket         string `json:"bucket"`
	Key            string `json:"key"`
	UploadId       string `json:"uploadId"`
}

// UploadPartArgs defines the optinoal argumets for uploading part.
type UploadPartArgs struct {
	ContentMD5        string
	ContentSha256     string
	ContentCrc32      string
	TrafficLimit      int64
	ContentCrc32c     string
	ContentCrc32cFlag bool
	ContentCrc64ECMA  string
}

// UploadPartCopyArgs defines the optional arguments of UploadPartCopy.
type UploadPartCopyArgs struct {
	SourceRange       string
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   string
	IfUnmodifiedSince string
	TrafficLimit      int64
	ContentCrc32c     string
	ContentCrc32cFlag bool
	ContentCrc64ECMA  string
}

type PutSymlinkArgs struct {
	ForbidOverwrite string
	StorageClass    string
	UserMeta        map[string]string
	SymlinkBucket   string
	ContentType     string
}

// UploadInfoType defines an uploaded part info structure.
type UploadInfoType struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"eTag"`
}

// CompleteMultipartUploadArgs defines the input arguments structure of CompleteMultipartUpload.
type CompleteMultipartUploadArgs struct {
	Parts             []UploadInfoType  `json:"parts"`
	UserMeta          map[string]string `json:"-"`
	Process           string            `json:"-"`
	ContentCrc32      string            `json:"-"`
	ContentCrc32c     string            `json:"-"`
	ContentCrc32cFlag bool              `json:"-"`
	ObjectExpires     int               `json:"-"`
	ContentCrc64ECMA  string            `json:"-"`
	IfMatch           string            `json:"-"`
	IfNoneMatch       string            `json:"-"`
}

// CompleteMultipartUploadResult defines the result structure of CompleteMultipartUpload.
type CompleteMultipartUploadResult struct {
	ResponseCommon   `json:"-"`
	Location         string `json:"location"`
	Bucket           string `json:"bucket"`
	Key              string `json:"key"`
	ETag             string `json:"eTag"`
	ContentCrc32     string `json:"-"`
	ContentCrc32c    string `json:"-"`
	VersionId        string `json:"-"`
	ContentCrc64ECMA string `json:"-"`
}

// ListPartsArgs defines the input optional arguments of listing parts information.
type ListPartsArgs struct {
	MaxParts         int
	PartNumberMarker string
}

type ListPartType struct {
	PartNumber   int    `json:"partNumber"`
	LastModified string `json:"lastModified"`
	ETag         string `json:"eTag"`
	Size         int    `json:"size"`
}

// ListPartsResult defines the parts info result from ListParts.
type ListPartsResult struct {
	ResponseCommon       `json:"-"`
	Bucket               string         `json:"bucket"`
	Key                  string         `json:"key"`
	UploadId             string         `json:"uploadId"`
	Initiated            string         `json:"initiated"`
	Owner                OwnerType      `json:"owner"`
	StorageClass         string         `json:"storageClass"`
	PartNumberMarker     int            `json:"partNumberMarker"`
	NextPartNumberMarker int            `json:"nextPartNumberMarker"`
	MaxParts             int            `json:"maxParts"`
	IsTruncated          bool           `json:"isTruncated"`
	Parts                []ListPartType `json:"parts"`
}

// ListMultipartUploadsArgs defines the optional arguments for ListMultipartUploads.
type ListMultipartUploadsArgs struct {
	Delimiter  string
	KeyMarker  string
	MaxUploads int
	Prefix     string
}

type ListMultipartUploadsType struct {
	Key          string    `json:"key"`
	UploadId     string    `json:"uploadId"`
	Owner        OwnerType `json:"owner"`
	Initiated    string    `json:"initiated"`
	StorageClass string    `json:"storageClass,omitempty"`
}

// ListMultipartUploadsResult defines the multipart uploads result structure.
type ListMultipartUploadsResult struct {
	ResponseCommon `json:"-"`
	Bucket         string                     `json:"bucket"`
	CommonPrefixes []PrefixType               `json:"commonPrefixes"`
	Delimiter      string                     `json:"delimiter"`
	Prefix         string                     `json:"prefix"`
	IsTruncated    bool                       `json:"isTruncated"`
	KeyMarker      string                     `json:"keyMarker"`
	MaxUploads     int                        `json:"maxUploads"`
	NextKeyMarker  string                     `json:"nextKeyMarker"`
	Uploads        []ListMultipartUploadsType `json:"uploads"`
}

type ArchiveRestoreArgs struct {
	RestoreTier string
	RestoreDays int
}

type GetBucketTrashResult struct {
	ResponseCommon `json:"-"`
	TrashDir       string `json:"trashDir"`
}

type PutBucketTrashReq struct {
	TrashDir string `json:"trashDir"`
}

type PutBucketNotificationReq struct {
	ResponseCommon `json:"-"`
	Notifications  []PutBucketNotificationSt `json:"notifications"`
}

type EncryptionKey struct {
	Key string `json:"key,omitempty"`
}

type PutBucketNotificationSt struct {
	Id          string                        `json:"id"`
	Name        string                        `json:"name"`
	AppId       string                        `json:"appId"`
	Status      string                        `json:"status"`
	Encryption  EncryptionKey                 `json:"encryption,omitempty"`
	Resources   []string                      `json:"resources"`
	Events      []string                      `json:"events"`
	Apps        []PutBucketNotificationAppsSt `json:"apps"`
	ContentType NotificationContentTypeSt     `json:"contentType,omitempty"`
	Quota       NotificationQuotaSt           `json:"quota,omitempty"`
}

type NotificationQuotaSt struct {
	QuotaDay int64   `json:"quotaDay,omitempty"`
	QuotaSec float64 `json:"quotaSec,omitempty"`
}

type PutBucketNotificationAppsSt struct {
	Id       string `json:"id"`
	EventUrl string `json:"eventUrl"`
	XVars    string `json:"xVars"`
	Cfc      string `json:"cfc"`
	XParams  string `json:"xParams"`
}

type NotificationContentTypeSt struct {
	Extensions []string `json:"extensions,omitempty"`
	MimeTypes  []string `json:"mimeTypes,omitempty"`
}

type MirrorAuthParams struct {
	AccessKeyId     string `json:"accessKeyId"`
	AccessKeySecret string `json:"accessKeySecret"`
}

type MirrorConfigurationRule struct {
	Prefix          string            `json:"prefix,omitempty"`
	SourceUrl       string            `json:"sourceUrl"`
	PassQueryString bool              `json:"passQuerystring"`
	Mode            string            `json:"mode"`
	StorageClass    string            `json:"storageClass"`
	PassHeaders     []string          `json:"passHeaders"`
	IgnoreHeaders   []string          `json:"ignoreHeaders"`
	CustomHeaders   []HeaderPair      `json:"customHeaders"`
	BackSourceUrl   string            `json:"backSourceUrl"`
	Resource        string            `json:"resource"`
	Suffix          string            `json:"suffix"`
	FixedKey        string            `json:"fixedKey"`
	PrefixReplace   string            `json:"prefixReplace"`
	Version         string            `json:"version"`
	AuthParams      *MirrorAuthParams `json:"authParams,omitempty"`
	BackAuthParams  *MirrorAuthParams `json:"backAuthParams,omitempty"`
	EnableUrlEncode bool              `json:"enableUrlEncode"`
}

type HeaderPair struct {
	HeaderName  string `json:"headerName"`
	HeaderValue string `json:"headerValue"`
}

type PutBucketMirrorArgs struct {
	ResponseCommon               `json:"-"`
	BucketMirroringConfiguration []MirrorConfigurationRule `json:"bucketMirroringConfiguration"`
}

type PutBucketTagArgs struct {
	Tags []Tag `json:"tags"`
}

type Tag struct {
	TagKey   string `json:"tagKey"`
	TagValue string `json:"tagValue"`
}

type GetBucketTagResult struct {
	ResponseCommon `json:"-"`
	Tags           []BucketTag `json:"tag"`
}

type BucketTag struct {
	TagKey   string `json:"tag_key"`
	TagValue string `json:"tag_value"`
}

type BosContext struct {
	PathStyleEnable bool
	Ctx             context.Context // for each request
	ApiVersion      string          // "v1", "v2"
	EnableCalcMd5   bool
	// the fallback metadata sink for the api functions taking no options
	ResponseCommon *ResponseCommon
}

func newDefaultBosContext() *BosContext {
	return &BosContext{
		PathStyleEnable: false,
		Ctx:             context.Background(),
		ApiVersion:      API_VERSION_V1,
		EnableCalcMd5:   true,
	}
}

type PutObjectTagArgs struct {
	ObjectTags []ObjectTags `json:"tagSet"`
}

type ObjectTags struct {
	TagInfo []ObjectTag `json:"tagInfo"`
}

type ObjectTag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type TagSet struct {
	TagInfo map[string]interface{} `json:"tagInfo,omitempty"`
}

type GetObjectTagResult struct {
	Code    string   `json:"code,omitempty"`
	Message string   `json:"message,omitempty"`
	TagSet  []TagSet `json:"tagSet,omitempty"`
}

type BosShareLinkArgs struct {
	Bucket          string `json:"bucket"`
	Endpoint        string `json:"endpoint"`
	Prefix          string `json:"prefix"`
	ShareCode       string `json:"shareCode"`
	DurationSeconds int64  `json:"durationSeconds"`
}

type BosShareResBody struct {
	ShareUrl       string `json:"shareUrl"`
	LinkExpireTime int64  `json:"linkExpireTime"`
	ShareCode      string `json:"shareCode"`
}

type BucketVersioningArgs struct {
	ResponseCommon `json:"-"`
	Status         string `json:"status"`
}

type InventoryDestination struct {
	TargetBucket string `json:"targetBucket"`
	TargetPrefix string `json:"targetPrefix,omitempty"`
	Format       string `json:"format"`
}

type BucketInventoryRule struct {
	Id                string               `json:"id"`
	Status            string               `json:"status"`
	Resource          []string             `json:"resource"`
	Schedule          string               `json:"schedule"`
	Destination       InventoryDestination `json:"destination"`
	MonthlyDate       int                  `json:"monthlyDate,omitempty"`
	IncObjectVersions string               `json:"includedObjectVersions,omitempty"`
}

type PutBucketInventoryArgs struct {
	ResponseCommon `json:"-"`
	Rule           BucketInventoryRule
}

type ListBucketInventoryResult struct {
	ResponseCommon `json:"-"`
	RuleList       []BucketInventoryRule `json:"inventoryRuleList"`
}

type BucketQuotaArgs struct {
	ResponseCommon       `json:"-"`
	MaxObjectCount       int64 `json:"maxObjectCount"`
	MaxCapacityMegaBytes int64 `json:"maxCapacityMegaBytes"`
}

type RequestPaymentArgs struct {
	ResponseCommon `json:"-"`
	RequestPayment string `json:"requestPayment"`
}

type InitBucketObjectLockArgs struct {
	RetentionDays int `json:"RetentionDays"`
}

type ExtendBucketObjectLockArgs struct {
	ExtendRetentionDays int `json:"extendRetentionDays"`
}

type BucketObjectLockResult struct {
	ResponseCommon `json:"-"`
	LockStatus     string `json:"lockStatus"`
	CreateDate     int64  `json:"createDate"`
	ExpirationDate int64  `json:"expirationDate"`
	RetentionDays  int    `json:"retentionDays"`
}

type UserQuotaArgs struct {
	ResponseCommon       `json:"-"`
	MaxBucketCount       int64 `json:"maxBucketCount"`
	MaxCapacityMegaBytes int64 `json:"maxCapacityMegaBytes"`
}

type Credentials struct {
	AccessKeyId     string `json:"accessKeyId,omitempty"`
	SecretAccessKey string `json:"secretAccessKey,omitempty"`
	SessionToken    string `json:"sessionToken,omitempty"`
	Expiration      string `json:"expiration,omitempty"`
}

type EventContent struct {
	Domain                 string      `json:"domain,omitempty"`
	Bucket                 string      `json:"bucket,omitempty"`
	Object                 string      `json:"object,omitempty"`
	ETag                   string      `json:"eTag,omitempty"`
	ContentType            string      `json:"contentType,omitempty"`
	CopySourceBucket       string      `json:"copySourceBucket,omitempty"`
	CopySourceObject       string      `json:"copySourceObject,omitempty"`
	CopySourceStorageClass string      `json:"copySourceStorageClass,omitempty"`
	StorageClass           string      `json:"storageClass,omitempty"`
	FileSize               int64       `json:"fileSize,omitempty"`
	LastModified           string      `json:"lastModified,omitempty"`
	Credentials            Credentials `json:"credentials,omitempty"`
}

type EventMessage struct {
	Version         string       `json:"version,omitempty"`
	EventFrom       string       `json:"eventFrom,omitempty"`
	EventId         string       `json:"eventId,omitempty"`
	EventOrigin     string       `json:"eventOrigin,omitempty"`
	EventType       string       `json:"eventType,omitempty"`
	EventTime       string       `json:"eventTime,omitempty"`
	ConfigurationId string       `json:"configurationId,omitempty"`
	Content         EventContent `json:"content,omitempty"`
	XVars           string       `json:"xVars,omitempty"`
}

type PostEventArgs struct {
	Events []EventMessage `json:"events,omitempty"`
}

// BucketObjectSetConfigurationArgs defines the request body of PutBucketObjectSetConfiguration
type BucketObjectSetConfigurationArgs struct {
	PathLevel        int   `json:"pathLevel"`
	StorageQuota     int64 `json:"storageQuota"`
	ObjectCountQuota int64 `json:"objectCountQuota"`
}

// BucketObjectSetConfigurationResult defines the result of GetBucketObjectSetConfiguration
type BucketObjectSetConfigurationResult struct {
	ResponseCommon   `json:"-"`
	PathLevel        int   `json:"pathLevel"`
	StorageQuota     int64 `json:"storageQuota"`
	ObjectCountQuota int64 `json:"objectCountQuota"`
}

// GetObjectSetResult defines the result of GetObjectSet, the server wraps the
// ObjectSet info in an "objectSet" field
type GetObjectSetResult struct {
	ResponseCommon `json:"-"`
	ObjectSet      ObjectSetSummary `json:"objectSet"`
}

// PutObjectSetArgs defines the optional request body of PutObjectSet
type PutObjectSetArgs struct {
	TagSet *ObjectSetTagSet `json:"tagSet,omitempty"`
}

// ListObjectSetArgs defines the optional arguments of ListObjectSet
type ListObjectSetArgs struct {
	Prefix  string
	Marker  string
	MaxKeys int
	// Tags filters ObjectSets that have all the given tags
	Tags []ObjectSetTag
}

type ObjectSetTag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type ObjectSetTagSet struct {
	Tags []ObjectSetTag `json:"tags,omitempty"`
}

type ObjectSetSummary struct {
	ObjectSetName string           `json:"objectSetName"`
	TagSet        *ObjectSetTagSet `json:"tagSet,omitempty"`
}

// ListObjectSetResult defines the result of ListObjectSet
type ListObjectSetResult struct {
	ResponseCommon `json:"-"`
	IsTruncated    bool               `json:"isTruncated"`
	NextMarker     string             `json:"nextMarker"`
	ObjectSets     []ObjectSetSummary `json:"objectSets"`
}

type ObjectSetStorageStat struct {
	Storage     int64 `json:"storage"`
	ObjectCount int64 `json:"objectCount"`
}

// GetObjectSetStorageResult defines the result of GetObjectSetStorage
type GetObjectSetStorageResult struct {
	ResponseCommon           `json:"-"`
	TotalStorageStat         ObjectSetStorageStat `json:"totalStorageStat"`
	StandardStorageStat      ObjectSetStorageStat `json:"standardStorageStat"`
	StandardIAStorageStat    ObjectSetStorageStat `json:"standardIAStorageStat"`
	ColdStorageStat          ObjectSetStorageStat `json:"coldStorageStat"`
	ArchiveStorageStat       ObjectSetStorageStat `json:"archiveStorageStat"`
	MazStandardStorageStat   ObjectSetStorageStat `json:"mazStandardStorageStat"`
	MazStandardIAStorageStat ObjectSetStorageStat `json:"mazStandardIAStorageStat"`
	MazColdStorageStat       ObjectSetStorageStat `json:"mazColdStorageStat"`
}

// ObjectSetQuotaArgs defines the request body of PutObjectSetQuota
type ObjectSetQuotaArgs struct {
	StorageQuota     int64 `json:"storageQuota"`
	ObjectCountQuota int64 `json:"objectCountQuota"`
}

// ObjectSetQuotaResult defines the result of GetObjectSetQuota
type ObjectSetQuotaResult struct {
	ResponseCommon   `json:"-"`
	StorageQuota     int64 `json:"storageQuota"`
	ObjectCountQuota int64 `json:"objectCountQuota"`
}
