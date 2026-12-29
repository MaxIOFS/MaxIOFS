package object

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/maxiofs/maxiofs/internal/metadata"
)

// StoredHeaders are the headers an object keeps from its write and is read
// with.
var StoredHeaders = metadata.StoredHeaders

// storedHeaderFields are o's fields of StoredHeaders, in their order.
func (o *Object) storedHeaderFields() []*string {
	return []*string{&o.CacheControl, &o.ContentDisposition, &o.ContentEncoding, &o.ContentLanguage, &o.Expires}
}

// SetStoredHeaders sets in h the headers o keeps.
func (o *Object) SetStoredHeaders(h http.Header) {
	for i, field := range o.storedHeaderFields() {
		if *field != "" {
			h.Set(StoredHeaders[i], *field)
		}
	}
}

// takeStoredHeaders gives o the headers m holds under their lowercase names.
func (o *Object) takeStoredHeaders(m map[string]string) {
	for i, field := range o.storedHeaderFields() {
		*field = m[strings.ToLower(StoredHeaders[i])]
	}
}

// toMetadataObject converts an object.Object to metadata.ObjectMetadata
func toMetadataObject(o *Object) *metadata.ObjectMetadata {
	if o == nil {
		return nil
	}

	metaObj := &metadata.ObjectMetadata{
		Key:                o.Key,
		Bucket:             o.Bucket,
		Size:               o.Size,
		LastModified:       o.LastModified,
		WrittenAt:          o.WrittenAt,
		Locations:          o.Locations,
		LocationsGen:       o.LocationsGen,
		ECData:             o.ECData,
		ECParity:           o.ECParity,
		ECBlock:            o.ECBlock,
		ETag:               o.ETag,
		ContentType:        o.ContentType,
		ContentDisposition: o.ContentDisposition,
		ContentEncoding:    o.ContentEncoding,
		CacheControl:       o.CacheControl,
		ContentLanguage:    o.ContentLanguage,
		Expires:            o.Expires,
		Metadata:           o.Metadata,
		StorageClass:       o.StorageClass,
		VersionID:          o.VersionID,
		IsLatest:           o.IsLatest,
		ChecksumAlgorithm:  o.ChecksumAlgorithm,
		ChecksumValue:      o.ChecksumValue,
		ChecksumType:       o.ChecksumType,
		PartChecksums:      o.PartChecksums,
		Parts:              o.Parts,
		SSEAlgorithm:       o.SSEAlgorithm,
		CustomerDEK:        o.CustomerDEK,
		CustomerDEKIV:      o.CustomerDEKIV,
		RestoreStatus:      o.RestoreStatus,
		RestoreExpiresAt:   o.RestoreExpiresAt,
	}

	// Object Lock - Retention
	if o.Retention != nil {
		metaObj.Retention = &metadata.RetentionMetadata{
			Mode:            o.Retention.Mode,
			RetainUntilDate: o.Retention.RetainUntilDate,
		}
	}

	// Object Lock - Legal Hold
	if o.LegalHold != nil {
		metaObj.LegalHold = (o.LegalHold.Status == LegalHoldStatusOn)
	}

	// Tags
	if o.Tags != nil && len(o.Tags.Tags) > 0 {
		tags := make(map[string]string)
		for _, tag := range o.Tags.Tags {
			tags[tag.Key] = tag.Value
		}
		metaObj.Tags = tags
	}

	// ACL
	if o.ACL != nil {
		metaObj.ACL = toMetadataACL(o.ACL)
	}

	return metaObj
}

// fromMetadataObject converts a metadata.ObjectMetadata to object.Object
func fromMetadataObject(mo *metadata.ObjectMetadata) *Object {
	if mo == nil {
		return nil
	}

	obj := &Object{
		Key:                mo.Key,
		Bucket:             mo.Bucket,
		Size:               mo.Size,
		LastModified:       mo.LastModified,
		WrittenAt:          mo.WrittenAt,
		Locations:          mo.Locations,
		LocationsGen:       mo.LocationsGen,
		ECData:             mo.ECData,
		ECParity:           mo.ECParity,
		ECBlock:            mo.ECBlock,
		ETag:               mo.ETag,
		ContentType:        mo.ContentType,
		ContentDisposition: mo.ContentDisposition,
		ContentEncoding:    mo.ContentEncoding,
		CacheControl:       mo.CacheControl,
		ContentLanguage:    mo.ContentLanguage,
		Expires:            mo.Expires,
		Metadata:           mo.Metadata,
		StorageClass:       mo.StorageClass,
		VersionID:          mo.VersionID,
		IsLatest:           mo.IsLatest,
		ChecksumAlgorithm:  mo.ChecksumAlgorithm,
		ChecksumValue:      mo.ChecksumValue,
		ChecksumType:       mo.ChecksumType,
		PartChecksums:      mo.PartChecksums,
		Parts:              mo.Parts,
		SSEAlgorithm:       mo.SSEAlgorithm,
		CustomerDEK:        mo.CustomerDEK,
		CustomerDEKIV:      mo.CustomerDEKIV,
		RestoreStatus:      mo.RestoreStatus,
		RestoreExpiresAt:   mo.RestoreExpiresAt,
	}

	// Object Lock - Retention
	if mo.Retention != nil {
		obj.Retention = &RetentionConfig{
			Mode:            mo.Retention.Mode,
			RetainUntilDate: mo.Retention.RetainUntilDate,
		}
	}

	// Object Lock - Legal Hold
	if mo.LegalHold {
		obj.LegalHold = &LegalHoldConfig{
			Status: LegalHoldStatusOn,
		}
	} else {
		obj.LegalHold = &LegalHoldConfig{
			Status: LegalHoldStatusOff,
		}
	}

	// Tags
	if len(mo.Tags) > 0 {
		tags := make([]Tag, 0, len(mo.Tags))
		for _, k := range slices.Sorted(maps.Keys(mo.Tags)) {
			tags = append(tags, Tag{Key: k, Value: mo.Tags[k]})
		}
		obj.Tags = &TagSet{Tags: tags}
	}

	// ACL
	if mo.ACL != nil {
		obj.ACL = fromMetadataACL(mo.ACL)
	}

	return obj
}

// toMetadataACL converts object.ACL to metadata.ACLMetadata
func toMetadataACL(acl *ACL) *metadata.ACLMetadata {
	if acl == nil {
		return nil
	}

	metaACL := &metadata.ACLMetadata{
		Owner: &metadata.Owner{
			ID:          acl.Owner.ID,
			DisplayName: acl.Owner.DisplayName,
		},
	}

	if len(acl.Grants) > 0 {
		metaACL.Grants = make([]metadata.Grant, len(acl.Grants))
		for i, grant := range acl.Grants {
			metaACL.Grants[i] = metadata.Grant{
				Grantee: &metadata.Grantee{
					Type:         grant.Grantee.Type,
					ID:           grant.Grantee.ID,
					DisplayName:  grant.Grantee.DisplayName,
					EmailAddress: grant.Grantee.EmailAddress,
					URI:          grant.Grantee.URI,
				},
				Permission: grant.Permission,
			}
		}
	}

	return metaACL
}

// fromMetadataACL converts metadata.ACLMetadata to object.ACL
func fromMetadataACL(acl *metadata.ACLMetadata) *ACL {
	if acl == nil {
		return nil
	}

	objACL := &ACL{}

	if acl.Owner != nil {
		objACL.Owner = Owner{
			ID:          acl.Owner.ID,
			DisplayName: acl.Owner.DisplayName,
		}
	}

	if len(acl.Grants) > 0 {
		objACL.Grants = make([]Grant, len(acl.Grants))
		for i, grant := range acl.Grants {
			grantee := Grantee{}
			if grant.Grantee != nil {
				grantee = Grantee{
					Type:         grant.Grantee.Type,
					ID:           grant.Grantee.ID,
					DisplayName:  grant.Grantee.DisplayName,
					EmailAddress: grant.Grantee.EmailAddress,
					URI:          grant.Grantee.URI,
				}
			}
			objACL.Grants[i] = Grant{
				Grantee:    grantee,
				Permission: grant.Permission,
			}
		}
	}

	return objACL
}

// toMetadataMultipartUpload converts object.MultipartUpload to metadata.MultipartUploadMetadata
func toMetadataMultipartUpload(mu *MultipartUpload) *metadata.MultipartUploadMetadata {
	if mu == nil {
		return nil
	}

	metaMU := &metadata.MultipartUploadMetadata{
		UploadID:     mu.UploadID,
		Bucket:       mu.Bucket,
		Key:          mu.Key,
		Initiated:    mu.Initiated,
		StorageClass: mu.StorageClass,
		Metadata:     mu.Metadata,
		TenantID:     mu.Initiator.TenantID,
		OwnerID:      mu.Initiator.UserID,
		InitiatorARN: mu.Initiator.ARN,

		PartDEK:        mu.PartDEK,
		PartDEKIV:      mu.PartDEKIV,
		PartKEKVersion: mu.PartKEKVersion,
		CustomerDEK:    mu.CustomerDEK,
		CustomerDEKIV:  mu.CustomerDEKIV,

		ChecksumAlgorithm: mu.ChecksumAlgorithm,
		ChecksumType:      mu.ChecksumType,
	}

	return metaMU
}

// fromMetadataMultipartUpload converts metadata.MultipartUploadMetadata to object.MultipartUpload
func fromMetadataMultipartUpload(mu *metadata.MultipartUploadMetadata) *MultipartUpload {
	if mu == nil {
		return nil
	}

	objMU := &MultipartUpload{
		UploadID:     mu.UploadID,
		Bucket:       mu.Bucket,
		Key:          mu.Key,
		Initiated:    mu.Initiated,
		StorageClass: mu.StorageClass,
		Metadata:     mu.Metadata,
		Parts:        []Part{}, // Parts must be fetched separately via ListParts
		Initiator:    UploadInitiator{UserID: mu.OwnerID, TenantID: mu.TenantID, ARN: mu.InitiatorARN},

		PartDEK:        mu.PartDEK,
		PartDEKIV:      mu.PartDEKIV,
		PartKEKVersion: mu.PartKEKVersion,
		CustomerDEK:    mu.CustomerDEK,
		CustomerDEKIV:  mu.CustomerDEKIV,

		ChecksumAlgorithm: mu.ChecksumAlgorithm,
		ChecksumType:      mu.ChecksumType,
	}

	return objMU
}
