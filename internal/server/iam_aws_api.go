package server

import (
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

const iamXMLNamespace = "https://iam.amazonaws.com/doc/2010-05-08/"

// iamHandler serves one IAM action for its caller.
type iamHandler func(s *Server, w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User, action string)

func byCaller(f func(*Server, http.ResponseWriter, *http.Request, auth.IAMManager, *auth.User)) iamHandler {
	return func(s *Server, w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User, _ string) {
		f(s, w, r, im, caller)
	}
}

func byAction(f func(*Server, http.ResponseWriter, *http.Request, auth.IAMManager, string)) iamHandler {
	return func(s *Server, w http.ResponseWriter, r *http.Request, im auth.IAMManager, _ *auth.User, action string) {
		f(s, w, r, im, action)
	}
}

func attaching(attach bool) iamHandler {
	return func(s *Server, w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User, action string) {
		s.iamAttachPolicy(w, r, im, caller, action, attach)
	}
}

// iamHandlers are the IAM actions and what serves each. The shared POST /
// dispatcher tells an IAM call from an STS one by them, not by the Version
// parameter, which clients do not always send.
var iamHandlers = map[string]iamHandler{
	// Identities
	"CreateUser": byCaller((*Server).iamCreateUser),
	"DeleteUser": byCaller((*Server).iamDeleteUser),
	"GetUser":    byCaller((*Server).iamGetUser),
	"ListUsers":  byCaller((*Server).iamListUsers),

	// Credentials
	"CreateAccessKey":      byCaller((*Server).iamCreateAccessKey),
	"DeleteAccessKey":      byCaller((*Server).iamDeleteAccessKey),
	"ListAccessKeys":       byCaller((*Server).iamListAccessKeys),
	"UpdateAccessKey":      byCaller((*Server).iamUpdateAccessKey),
	"GetAccessKeyLastUsed": byCaller((*Server).iamGetAccessKeyLastUsed),

	// Managed policies
	"CreatePolicy": byCaller((*Server).iamCreatePolicy),
	"DeletePolicy": byCaller((*Server).iamDeletePolicy),
	"GetPolicy":    byCaller((*Server).iamGetPolicy),
	"ListPolicies": byCaller((*Server).iamListPolicies),

	// Policy versions
	"CreatePolicyVersion":     byCaller((*Server).iamCreatePolicyVersion),
	"GetPolicyVersion":        byCaller((*Server).iamGetPolicyVersion),
	"ListPolicyVersions":      byCaller((*Server).iamListPolicyVersions),
	"DeletePolicyVersion":     byCaller((*Server).iamDeletePolicyVersion),
	"SetDefaultPolicyVersion": byCaller((*Server).iamSetDefaultPolicyVersion),

	// Inline policies, one implementation for each kind of target
	"PutUserPolicy": byAction((*Server).iamPutInlinePolicy), "PutRolePolicy": byAction((*Server).iamPutInlinePolicy),
	"PutGroupPolicy": byAction((*Server).iamPutInlinePolicy),
	"GetUserPolicy":  byAction((*Server).iamGetInlinePolicy), "GetRolePolicy": byAction((*Server).iamGetInlinePolicy),
	"GetGroupPolicy":   byAction((*Server).iamGetInlinePolicy),
	"DeleteUserPolicy": byAction((*Server).iamDeleteInlinePolicy), "DeleteRolePolicy": byAction((*Server).iamDeleteInlinePolicy),
	"DeleteGroupPolicy": byAction((*Server).iamDeleteInlinePolicy),
	"ListUserPolicies":  byAction((*Server).iamListInlinePolicies), "ListRolePolicies": byAction((*Server).iamListInlinePolicies),
	"ListGroupPolicies": byAction((*Server).iamListInlinePolicies),

	// Attachments, likewise
	"AttachUserPolicy": attaching(true), "AttachRolePolicy": attaching(true), "AttachGroupPolicy": attaching(true),
	"DetachUserPolicy": attaching(false), "DetachRolePolicy": attaching(false), "DetachGroupPolicy": attaching(false),
	"ListAttachedUserPolicies":  byAction((*Server).iamListAttachedPolicies),
	"ListAttachedRolePolicies":  byAction((*Server).iamListAttachedPolicies),
	"ListAttachedGroupPolicies": byAction((*Server).iamListAttachedPolicies),

	// Roles
	"CreateRole":             byCaller((*Server).iamCreateRole),
	"GetRole":                byCaller((*Server).iamGetRole),
	"ListRoles":              byCaller((*Server).iamListRoles),
	"DeleteRole":             byCaller((*Server).iamDeleteRole),
	"UpdateAssumeRolePolicy": byCaller((*Server).iamUpdateAssumeRolePolicy),
}

// IsIAMAction reports whether an Action belongs to the IAM protocol.
func IsIAMAction(action string) bool { return iamHandlers[action] != nil }

// iamSTSEndpointForSOSAPI returns the URL to advertise to Veeam as both the IAM
func (s *Server) iamSTSEndpointForSOSAPI() string {
	if s.settingsManager == nil {
		return ""
	}
	if enabled, err := s.settingsManager.GetBool("security.iam_api_enabled"); err != nil || !enabled {
		return ""
	}
	if _, ok := s.authManager.(auth.IAMManager); !ok {
		return ""
	}

	return s.config.PublicAPIURL
}

// --- response documents ---

type iamResponseMetadata struct {
	RequestID string `xml:"RequestId"`
}

// iamResponse wraps any IAM result. Both element names are set at runtime from
// the action, which is what keeps forty near-identical wrapper structs from
// existing.
type iamResponse struct {
	XMLName  xml.Name
	Xmlns    string `xml:"xmlns,attr"`
	Result   interface{}
	Metadata iamResponseMetadata `xml:"ResponseMetadata"`
}

type iamUserDoc struct {
	XMLName    xml.Name `xml:"User"`
	Path       string   `xml:"Path"`
	UserName   string   `xml:"UserName"`
	UserID     string   `xml:"UserId"`
	Arn        string   `xml:"Arn"`
	CreateDate string   `xml:"CreateDate"`
}

type iamAccessKeyDoc struct {
	XMLName         xml.Name `xml:"AccessKey"`
	UserName        string   `xml:"UserName"`
	AccessKeyID     string   `xml:"AccessKeyId"`
	Status          string   `xml:"Status"`
	SecretAccessKey string   `xml:"SecretAccessKey,omitempty"`
	CreateDate      string   `xml:"CreateDate"`
}

type iamAccessKeyMetadataDoc struct {
	UserName    string `xml:"UserName"`
	AccessKeyID string `xml:"AccessKeyId"`
	Status      string `xml:"Status"`
	CreateDate  string `xml:"CreateDate"`
}

type iamPolicyDoc struct {
	XMLName          xml.Name `xml:"Policy"`
	PolicyName       string   `xml:"PolicyName"`
	PolicyID         string   `xml:"PolicyId"`
	Arn              string   `xml:"Arn"`
	Path             string   `xml:"Path"`
	DefaultVersionID string   `xml:"DefaultVersionId"`
	AttachmentCount  int      `xml:"AttachmentCount"`
	IsAttachable     bool     `xml:"IsAttachable"`
	Description      string   `xml:"Description,omitempty"`
	CreateDate       string   `xml:"CreateDate"`
	UpdateDate       string   `xml:"UpdateDate"`
}

type iamPolicyVersionDoc struct {
	XMLName          xml.Name `xml:"PolicyVersion"`
	Document         string   `xml:"Document"`
	VersionID        string   `xml:"VersionId"`
	IsDefaultVersion bool     `xml:"IsDefaultVersion"`
	CreateDate       string   `xml:"CreateDate"`
}

type iamRoleDoc struct {
	XMLName                  xml.Name `xml:"Role"`
	Path                     string   `xml:"Path"`
	RoleName                 string   `xml:"RoleName"`
	RoleID                   string   `xml:"RoleId"`
	Arn                      string   `xml:"Arn"`
	AssumeRolePolicyDocument string   `xml:"AssumeRolePolicyDocument"`
	MaxSessionDuration       int      `xml:"MaxSessionDuration"`
	Description              string   `xml:"Description,omitempty"`
	CreateDate               string   `xml:"CreateDate"`
}

type iamAttachedPolicyDoc struct {
	PolicyName string `xml:"PolicyName"`
	PolicyArn  string `xml:"PolicyArn"`
}

// iamEmptyResult is the body of the actions that return nothing but still need
// a well-formed response envelope.
type iamEmptyResult struct {
	XMLName xml.Name
}

type iamErrorResponse struct {
	XMLName xml.Name `xml:"ErrorResponse"`
	Xmlns   string   `xml:"xmlns,attr"`
	Error   struct {
		Type    string `xml:"Type"`
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
	RequestID string `xml:"RequestId"`
}

// --- dispatcher ---

// handleAWSIAMRequest serves the IAM query protocol. The form has already been
// parsed by the shared POST / dispatcher.
func (s *Server) handleAWSIAMRequest(w http.ResponseWriter, r *http.Request) {
	action := r.PostForm.Get("Action")

	iamManager, ok := s.authManager.(auth.IAMManager)
	if !ok {
		writeIAMError(w, r, http.StatusServiceUnavailable, "ServiceFailure", "IAM is not available on this server.")
		return
	}

	if enabled, err := s.settingsManager.GetBool("security.iam_api_enabled"); err != nil || !enabled {
		writeIAMError(w, r, http.StatusForbidden, "AccessDenied", "The IAM API is disabled on this server.")
		return
	}

	caller, err := s.authorizeIAMCaller(r)
	if err != nil {
		s.auditIAMDenial(r, action, err.Error())
		writeIAMError(w, r, http.StatusForbidden, "AccessDenied", "Access denied.")
		return
	}

	handler := iamHandlers[action]
	if handler == nil {
		writeIAMError(w, r, http.StatusBadRequest, "InvalidAction",
			"The action "+action+" is not valid for this endpoint.")
		return
	}
	handler(s, w, r, iamManager, caller, action)
}

// authorizeIAMCaller establishes who is making an IAM call and that they are
// allowed to. The signature has already been verified by the S3 middleware;
// what is checked here is the kind of credential and the capability.
func (s *Server) authorizeIAMCaller(r *http.Request) (*auth.User, error) {
	user, ok := auth.GetUserFromContext(r.Context())
	if !ok || user == nil {
		return nil, errors.New("request was not signed with valid credentials")
	}
	if stsRequestSignedWithTemporaryCredential(r) {
		return nil, errors.New("temporary credentials cannot manage IAM entities")
	}
	if !auth.CheckCapabilityInContext(r.Context(), s.authManager, auth.CapIAMManage) {
		return nil, errors.New("caller lacks the iam:manage capability")
	}
	return user, nil
}

// --- identities ---

func (s *Server) iamCreateUser(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	userName := r.PostForm.Get("UserName")

	user, err := im.CreateIAMUser(r.Context(), userName, r.PostForm.Get("Path"), caller.TenantID)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	s.auditChange(r, adminChange{event: audit.EventTypeUserCreated, resourceType: audit.ResourceTypeUser, id: user.ID, name: user.Username})
	s.afterIAMWrite(r.Context())

	writeIAMXML(w, r, "CreateUser", &iamUserDoc{
		Path:       iamPathOf(user),
		UserName:   user.Username,
		UserID:     user.ID,
		Arn:        auth.IAMUserARN(user.Username),
		CreateDate: iamTime(user.CreatedAt),
	})
}

func (s *Server) iamDeleteUser(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	userName := r.PostForm.Get("UserName")
	// The tombstones have to name what the delete removed, so the identity is
	// resolved before it stops existing.
	target, err := s.iamGetUserForCaller(r, im, caller, userName)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	userID := target.ID
	// As in the console: the last active global administrator by the admin
	// role is not deleted.
	if isGlobalAdminByRole(target) && target.Status == auth.UserStatusActive {
		another, err := s.anotherGlobalAdminByRole(r.Context(), target.ID)
		if err != nil {
			writeIAMError(w, r, http.StatusInternalServerError, "ServiceFailure", "Failed to verify the global administrators.")
			return
		}
		if !another {
			writeIAMError(w, r, http.StatusConflict, "DeleteConflict",
				"Cannot delete the last global administrator with the admin role. Give the role to another user first.")
			return
		}
	}
	userChanged := s.changedAt(r.Context(), cluster.EntityTypeUser, userID)
	held, err := s.iamHeldByTargets(r.Context(), auth.IAMTargetUser, userID)
	if err != nil {
		writeIAMError(w, r, http.StatusInternalServerError, "ServiceFailure", "Failed to read what the user holds.")
		return
	}

	if err := im.DeleteIAMUser(r.Context(), userName); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.recordClusterDeletion(r.Context(), cluster.EntityTypeUser, userID, userChanged, "user")
	s.recordIAMDeletions(r.Context(), held)
	s.auditChange(r, adminChange{event: audit.EventTypeUserDeleted, resourceType: audit.ResourceTypeUser, id: userID, name: target.Username})

	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "DeleteUser")
}

func (s *Server) iamGetUser(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	// AWS treats GetUser with no UserName as "describe me".
	user, err := s.iamUserOfRequest(r, im, caller)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	writeIAMXML(w, r, "GetUser", &iamUserDoc{
		Path:       iamPathOf(user),
		UserName:   user.Username,
		UserID:     user.ID,
		Arn:        auth.IAMUserARN(user.Username),
		CreateDate: iamTime(user.CreatedAt),
	})
}

func (s *Server) iamListUsers(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	users, err := im.ListIAMUsers(r.Context())
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	type result struct {
		XMLName     xml.Name
		Users       []iamUserDoc `xml:"Users>member"`
		IsTruncated bool         `xml:"IsTruncated"`
	}
	out := &result{XMLName: xml.Name{Local: "ListUsersResult"}}
	for _, u := range users {
		if caller != nil && caller.TenantID != "" && u.TenantID != caller.TenantID {
			continue
		}
		out.Users = append(out.Users, iamUserDoc{
			Path:       iamPathOf(u),
			UserName:   u.Username,
			UserID:     u.ID,
			Arn:        auth.IAMUserARN(u.Username),
			CreateDate: iamTime(u.CreatedAt),
		})
	}
	writeIAMResult(w, r, "ListUsers", out)
}

// --- credentials ---

func (s *Server) iamCreateAccessKey(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	user, err := s.iamUserOfRequest(r, im, caller)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	key, err := s.createAccessKey(r, caller, user)
	var quota *accessKeyQuotaError
	if errors.As(err, &quota) {
		writeIAMError(w, r, http.StatusConflict, "LimitExceeded", err.Error())
		return
	}
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.afterIAMWrite(r.Context())

	writeIAMXML(w, r, "CreateAccessKey", &iamAccessKeyDoc{
		UserName:        user.Username,
		AccessKeyID:     key.AccessKeyID,
		Status:          "Active",
		SecretAccessKey: key.SecretAccessKey,
		CreateDate:      iamTime(key.CreatedAt),
	})
}

// iamKeyOfRequest is the key AccessKeyId names, of the user the request
// names or of the caller, with that user; false when it answered the request.
func (s *Server) iamKeyOfRequest(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) (*auth.User, *auth.AccessKey, bool) {
	accessKeyID := r.PostForm.Get("AccessKeyId")
	if accessKeyID == "" {
		writeIAMError(w, r, http.StatusBadRequest, "ValidationError", "AccessKeyId is required.")
		return nil, nil, false
	}
	user, err := s.iamUserOfRequest(r, im, caller)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return nil, nil, false
	}
	// As in AWS, a key of another user than the one named does not exist here.
	key, err := s.authManager.GetAccessKey(r.Context(), accessKeyID)
	if err != nil || key.UserID != user.ID {
		writeIAMError(w, r, http.StatusNotFound, "NoSuchEntity", "The access key does not exist.")
		return nil, nil, false
	}
	return user, key, true
}

func (s *Server) iamDeleteAccessKey(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	user, key, ok := s.iamKeyOfRequest(w, r, im, caller)
	if !ok {
		return
	}
	if err := s.deleteAccessKey(r, caller, user.TenantID, key); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "DeleteAccessKey")
}

// iamKeyStatuses are the statuses of a key as AWS spells them.
var iamKeyStatuses = map[string]string{"Active": auth.AccessKeyStatusActive, "Inactive": auth.AccessKeyStatusInactive}

func (s *Server) iamUpdateAccessKey(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	status, ok := iamKeyStatuses[r.PostForm.Get("Status")]
	if !ok {
		writeIAMError(w, r, http.StatusBadRequest, "ValidationError", "Status must be Active or Inactive.")
		return
	}
	user, key, ok := s.iamKeyOfRequest(w, r, im, caller)
	if !ok {
		return
	}
	if err := s.setAccessKeyStatus(r, caller, user.TenantID, key, status); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "UpdateAccessKey")
}

// iamGetAccessKeyLastUsed tells a key's user and when the key was last used.
// MaxIOFS records neither the service nor the region, which AWS gives as N/A
// when it does not know them.
func (s *Server) iamGetAccessKeyLastUsed(w http.ResponseWriter, r *http.Request, _ auth.IAMManager, caller *auth.User) {
	accessKeyID := r.PostForm.Get("AccessKeyId")
	if accessKeyID == "" {
		writeIAMError(w, r, http.StatusBadRequest, "ValidationError", "AccessKeyId is required.")
		return
	}
	key, err := s.authManager.GetAccessKey(r.Context(), accessKeyID)
	var owner *auth.User
	if err == nil {
		owner, err = s.authManager.GetUser(r.Context(), key.UserID)
	}
	// As in AWS, a key of another tenant does not exist here.
	if err != nil || !callerReaches(caller, owner) {
		writeIAMError(w, r, http.StatusNotFound, "NoSuchEntity", "The access key does not exist.")
		return
	}

	type lastUsed struct {
		LastUsedDate string `xml:"LastUsedDate,omitempty"`
		ServiceName  string `xml:"ServiceName"`
		Region       string `xml:"Region"`
	}
	type result struct {
		XMLName  xml.Name
		UserName string   `xml:"UserName"`
		LastUsed lastUsed `xml:"AccessKeyLastUsed"`
	}
	out := &result{XMLName: xml.Name{Local: "GetAccessKeyLastUsedResult"}, UserName: owner.Username,
		LastUsed: lastUsed{ServiceName: "N/A", Region: "N/A"}}
	if key.LastUsed > 0 {
		out.LastUsed.LastUsedDate = iamTime(key.LastUsed)
	}
	writeIAMResult(w, r, "GetAccessKeyLastUsed", out)
}

func (s *Server) iamListAccessKeys(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	user, err := s.iamUserOfRequest(r, im, caller)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	keys, err := s.authManager.ListAccessKeys(r.Context(), user.ID)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	type result struct {
		XMLName     xml.Name
		Keys        []iamAccessKeyMetadataDoc `xml:"AccessKeyMetadata>member"`
		IsTruncated bool                      `xml:"IsTruncated"`
	}
	out := &result{XMLName: xml.Name{Local: "ListAccessKeysResult"}}
	for _, k := range keys {
		status := "Active"
		if k.Status != auth.AccessKeyStatusActive {
			status = "Inactive"
		}
		out.Keys = append(out.Keys, iamAccessKeyMetadataDoc{
			UserName:    user.Username,
			AccessKeyID: k.AccessKeyID,
			Status:      status,
			CreateDate:  iamTime(k.CreatedAt),
		})
	}
	writeIAMResult(w, r, "ListAccessKeys", out)
}

// --- managed policies ---

func (s *Server) iamCreatePolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := im.CreateIAMPolicy(r.Context(),
		r.PostForm.Get("PolicyName"), r.PostForm.Get("Path"),
		r.PostForm.Get("Description"), r.PostForm.Get("PolicyDocument"), caller.TenantID)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.auditChange(r, iamPolicyChange(audit.EventTypePolicyCreated, policy.Name, nil))
	s.afterIAMWrite(r.Context())
	writeIAMXML(w, r, "CreatePolicy", iamPolicyDocOf(policy, 0))
}

func (s *Server) iamGetPolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := s.iamPolicyFromRequest(r, im, caller, iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	writeIAMXML(w, r, "GetPolicy", iamPolicyDocOf(policy, im.CountIAMPolicyAttachments(r.Context(), policy.Name)))
}

func (s *Server) iamListPolicies(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policies, err := im.ListIAMPolicies(r.Context())
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	type result struct {
		XMLName     xml.Name
		Policies    []iamPolicyDoc `xml:"Policies>member"`
		IsTruncated bool           `xml:"IsTruncated"`
	}
	out := &result{XMLName: xml.Name{Local: "ListPoliciesResult"}}
	for _, p := range policies {
		if !iamVisibleToCaller(caller, p.TenantID) {
			continue
		}
		out.Policies = append(out.Policies, *iamPolicyDocOf(p, im.CountIAMPolicyAttachments(r.Context(), p.Name)))
	}
	writeIAMResult(w, r, "ListPolicies", out)
}

func (s *Server) iamDeletePolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := s.iamPolicyFromRequest(r, im, caller, iamWrite)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	gone := s.iamAboutToDelete(r.Context(), cluster.EntityTypeIAMPolicy, policy.Name)
	if err := im.DeleteIAMPolicy(r.Context(), policy.Name); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.recordIAMDeletions(r.Context(), gone)
	s.auditChange(r, iamPolicyChange(audit.EventTypePolicyDeleted, policy.Name, nil))
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "DeletePolicy")
}

// --- policy versions ---

func (s *Server) iamCreatePolicyVersion(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := s.iamPolicyFromRequest(r, im, caller, iamWrite)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	setDefault := strings.EqualFold(r.PostForm.Get("SetAsDefault"), "true")
	// The default version is what the policy grants wherever it is attached.
	if setDefault && s.iamRefuseBeyondCaller(w, r, r.PostForm.Get("PolicyDocument")) {
		return
	}
	version, err := im.CreateIAMPolicyVersion(r.Context(), policy.Name, r.PostForm.Get("PolicyDocument"), setDefault)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.auditChange(r, iamPolicyChange(audit.EventTypePolicyUpdated, policy.Name,
		map[string]interface{}{"version": version.VersionID, "default": setDefault}))
	s.afterIAMWrite(r.Context())
	writeIAMXML(w, r, "CreatePolicyVersion", iamPolicyVersionDocOf(version))
}

func (s *Server) iamGetPolicyVersion(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := s.iamPolicyFromRequest(r, im, caller, iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	version, err := im.GetIAMPolicyVersion(r.Context(), policy.Name, r.PostForm.Get("VersionId"))
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	writeIAMXML(w, r, "GetPolicyVersion", iamPolicyVersionDocOf(version))
}

func (s *Server) iamListPolicyVersions(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := s.iamPolicyFromRequest(r, im, caller, iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	versions, err := im.ListIAMPolicyVersions(r.Context(), policy.Name)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	type result struct {
		XMLName     xml.Name
		Versions    []iamPolicyVersionDoc `xml:"Versions>member"`
		IsTruncated bool                  `xml:"IsTruncated"`
	}
	out := &result{XMLName: xml.Name{Local: "ListPolicyVersionsResult"}}
	for _, v := range versions {
		out.Versions = append(out.Versions, *iamPolicyVersionDocOf(v))
	}
	writeIAMResult(w, r, "ListPolicyVersions", out)
}

func (s *Server) iamDeletePolicyVersion(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := s.iamPolicyFromRequest(r, im, caller, iamWrite)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	if err := im.DeleteIAMPolicyVersion(r.Context(), policy.Name, r.PostForm.Get("VersionId")); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.auditChange(r, iamPolicyChange(audit.EventTypePolicyUpdated, policy.Name,
		map[string]interface{}{"version": r.PostForm.Get("VersionId")}))
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "DeletePolicyVersion")
}

func (s *Server) iamSetDefaultPolicyVersion(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	policy, err := s.iamPolicyFromRequest(r, im, caller, iamWrite)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	version, err := im.GetIAMPolicyVersion(r.Context(), policy.Name, r.PostForm.Get("VersionId"))
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	if s.iamRefuseBeyondCaller(w, r, version.Document) {
		return
	}
	if err := im.SetDefaultIAMPolicyVersion(r.Context(), policy.Name, r.PostForm.Get("VersionId")); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.auditChange(r, iamPolicyChange(audit.EventTypePolicyUpdated, policy.Name,
		map[string]interface{}{"version": version.VersionID, "default": true}))
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "SetDefaultPolicyVersion")
}

// --- inline policies ---

func (s *Server) iamPutInlinePolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, action string) {
	targetType, targetID, err := s.iamResolveTarget(r, im, action, iamWrite)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	if s.iamRefuseBeyondCaller(w, r, r.PostForm.Get("PolicyDocument")) {
		return
	}
	if err := im.PutIAMInlinePolicy(r.Context(), targetType, targetID,
		r.PostForm.Get("PolicyName"), r.PostForm.Get("PolicyDocument")); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.auditChange(r, iamPermissionsChange(r, targetType, targetID, r.PostForm.Get("PolicyName")))
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, action)
}

func (s *Server) iamGetInlinePolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, action string) {
	targetType, targetID, err := s.iamResolveTarget(r, im, action, iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	inline, err := im.GetIAMInlinePolicy(r.Context(), targetType, targetID, r.PostForm.Get("PolicyName"))
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	// The document goes back as it was stored. AWS returns it URL-encoded, but
	// nothing in this ecosystem agrees on that and a client that gets raw JSON
	// where it expected raw JSON is the common case.
	type result struct {
		XMLName        xml.Name
		TargetName     string `xml:"-"`
		PolicyName     string `xml:"PolicyName"`
		PolicyDocument string `xml:"PolicyDocument"`
	}
	out := &result{
		XMLName:        xml.Name{Local: action + "Result"},
		PolicyName:     inline.Name,
		PolicyDocument: inline.Document,
	}
	writeIAMResult(w, r, action, out)
}

func (s *Server) iamDeleteInlinePolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, action string) {
	targetType, targetID, err := s.iamResolveTarget(r, im, action, iamWrite)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	policyName := r.PostForm.Get("PolicyName")
	gone := s.iamAboutToDelete(r.Context(), cluster.EntityTypeIAMInlinePolicy,
		cluster.IAMInlinePolicyID(targetType, targetID, policyName))
	if err := im.DeleteIAMInlinePolicy(r.Context(), targetType, targetID, policyName); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.recordIAMDeletions(r.Context(), gone)
	s.auditChange(r, iamPermissionsChange(r, targetType, targetID, policyName))
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, action)
}

func (s *Server) iamListInlinePolicies(w http.ResponseWriter, r *http.Request, im auth.IAMManager, action string) {
	targetType, targetID, err := s.iamResolveTarget(r, im, action, iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	policies, err := im.ListIAMInlinePolicies(r.Context(), targetType, targetID)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	type result struct {
		XMLName     xml.Name
		Names       []string `xml:"PolicyNames>member"`
		IsTruncated bool     `xml:"IsTruncated"`
	}
	out := &result{XMLName: xml.Name{Local: action + "Result"}}
	for _, p := range policies {
		out.Names = append(out.Names, p.Name)
	}
	writeIAMResult(w, r, action, out)
}

// --- attachments ---

func (s *Server) iamAttachPolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User, action string, attach bool) {
	targetType, targetID, err := s.iamResolveTarget(r, im, action, iamWrite)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	policyName, err := iamPolicyNameFromARN(r.PostForm.Get("PolicyArn"))
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	// Attaching is a read of the policy and a write to the target: a tenant may
	// hand its own identities a deployment-wide policy, never another tenant's.
	policy, err := s.iamPolicyForCaller(r, im, caller, policyName, iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	if attach && s.iamRefuseBeyondCaller(w, r, policy.Document) {
		return
	}

	var gone []iamDeletion
	if attach {
		err = im.AttachIAMPolicy(r.Context(), policyName, targetType, targetID)
	} else {
		gone = s.iamAboutToDelete(r.Context(), cluster.EntityTypeIAMAttachment,
			cluster.IAMAttachmentID(policyName, targetType, targetID))
		err = im.DetachIAMPolicy(r.Context(), policyName, targetType, targetID)
	}
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	if !attach {
		s.recordIAMDeletions(r.Context(), gone)
	}
	s.auditChange(r, iamPermissionsChange(r, targetType, targetID, policyName))
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, action)
}

func (s *Server) iamListAttachedPolicies(w http.ResponseWriter, r *http.Request, im auth.IAMManager, action string) {
	targetType, targetID, err := s.iamResolveTarget(r, im, action, iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	policies, err := im.ListAttachedIAMPolicies(r.Context(), targetType, targetID)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	type result struct {
		XMLName     xml.Name
		Policies    []iamAttachedPolicyDoc `xml:"AttachedPolicies>member"`
		IsTruncated bool                   `xml:"IsTruncated"`
	}
	out := &result{XMLName: xml.Name{Local: action + "Result"}}
	for _, p := range policies {
		out.Policies = append(out.Policies, iamAttachedPolicyDoc{PolicyName: p.Name, PolicyArn: p.ARN})
	}
	writeIAMResult(w, r, action, out)
}

// --- roles ---

func (s *Server) iamCreateRole(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	maxDuration := 0
	if raw := r.PostForm.Get("MaxSessionDuration"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeIAMError(w, r, http.StatusBadRequest, "ValidationError", "MaxSessionDuration must be an integer.")
			return
		}
		maxDuration = parsed
	}

	role, err := im.CreateIAMRole(r.Context(),
		r.PostForm.Get("RoleName"), r.PostForm.Get("Path"), r.PostForm.Get("Description"),
		r.PostForm.Get("AssumeRolePolicyDocument"), maxDuration, caller.TenantID)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	s.auditChange(r, iamRoleChange(audit.EventTypeRoleCreated, role.Name))
	s.afterIAMWrite(r.Context())
	writeIAMXML(w, r, "CreateRole", iamRoleDocOf(role))
}

func (s *Server) iamGetRole(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	role, err := s.iamRoleForCaller(r, im, caller, r.PostForm.Get("RoleName"), iamRead)
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	writeIAMXML(w, r, "GetRole", iamRoleDocOf(role))
}

func (s *Server) iamListRoles(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	roles, err := im.ListIAMRoles(r.Context())
	if err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}

	type result struct {
		XMLName     xml.Name
		Roles       []iamRoleDoc `xml:"Roles>member"`
		IsTruncated bool         `xml:"IsTruncated"`
	}
	out := &result{XMLName: xml.Name{Local: "ListRolesResult"}}
	for _, role := range roles {
		if !iamVisibleToCaller(caller, role.TenantID) {
			continue
		}
		out.Roles = append(out.Roles, *iamRoleDocOf(role))
	}
	writeIAMResult(w, r, "ListRoles", out)
}

func (s *Server) iamDeleteRole(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	roleName := r.PostForm.Get("RoleName")
	if _, err := s.iamRoleForCaller(r, im, caller, roleName, iamWrite); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	role := s.iamAboutToDelete(r.Context(), cluster.EntityTypeIAMRole, roleName)
	held, err := s.iamHeldByTargets(r.Context(), auth.IAMTargetRole, roleName)
	if err != nil {
		writeIAMError(w, r, http.StatusInternalServerError, "ServiceFailure", "Failed to read what the role holds.")
		return
	}

	if err := im.DeleteIAMRole(r.Context(), roleName); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.recordIAMDeletions(r.Context(), role, held)
	s.auditChange(r, iamRoleChange(audit.EventTypeRoleDeleted, roleName))

	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "DeleteRole")
}

func (s *Server) iamUpdateAssumeRolePolicy(w http.ResponseWriter, r *http.Request, im auth.IAMManager, caller *auth.User) {
	roleName := r.PostForm.Get("RoleName")
	if _, err := s.iamRoleForCaller(r, im, caller, roleName, iamWrite); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	if err := im.UpdateIAMRoleTrustPolicy(r.Context(), roleName, r.PostForm.Get("PolicyDocument")); err != nil {
		writeIAMErrorFor(w, r, err)
		return
	}
	s.auditChange(r, iamRoleChange(audit.EventTypeRoleUpdated, roleName))
	s.afterIAMWrite(r.Context())
	writeIAMEmpty(w, r, "UpdateAssumeRolePolicy")
}

// --- helpers ---

// iamScope says whether the caller is about to read an entity or change it.
// A tenant reads the deployment-wide entities — it can assume those roles and
// attach those policies — but changes only its own.
type iamScope bool

const (
	iamRead  iamScope = false
	iamWrite iamScope = true
)

// iamResolveTarget works out which entity a policy action applies to from the
// action name and the UserName / RoleName / GroupName parameter that goes with it.
func (s *Server) iamResolveTarget(r *http.Request, im auth.IAMManager, action string, scope iamScope) (string, string, error) {
	caller, _ := auth.GetUserFromContext(r.Context())
	switch {
	case strings.Contains(action, "User"):
		name := r.PostForm.Get("UserName")
		user, err := s.iamGetUserForCaller(r, im, caller, name)
		if err != nil {
			return "", "", err
		}
		return auth.IAMTargetUser, user.ID, nil

	case strings.Contains(action, "Role"):
		name := r.PostForm.Get("RoleName")
		if _, err := s.iamRoleForCaller(r, im, caller, name, scope); err != nil {
			return "", "", err
		}
		// Roles key on their name: it is their primary key and their ARN.
		return auth.IAMTargetRole, name, nil

	case strings.Contains(action, "Group"):
		group, err := s.iamGroupForCaller(r, caller, r.PostForm.Get("GroupName"))
		if err != nil {
			return "", "", err
		}
		return auth.IAMTargetGroup, group.ID, nil
	}
	return "", "", auth.ErrIAMInvalidInput
}

// iamGroupForCaller resolves GroupName inside the caller's namespace. A tenant
// never reaches the deployment-wide groups: their members belong to other
// tenants, so a policy attached there would act outside the tenant. A global
// administrator resolves the deployment-wide groups, and names a tenant's own
// with TenantId — an extension to the protocol, since AWS has no tenants.
func (s *Server) iamGroupForCaller(r *http.Request, caller *auth.User, name string) (*auth.Group, error) {
	if caller == nil {
		return nil, auth.ErrAccessDenied
	}
	tenantID := caller.TenantID
	if tenantID == "" {
		tenantID = strings.TrimSpace(r.PostForm.Get("TenantId"))
	}

	group, err := s.authManager.GetGroupByName(r.Context(), name, tenantID)
	if err != nil || group == nil {
		return nil, fmt.Errorf("%w: group %q", auth.ErrIAMNoSuchEntity, name)
	}
	return group, nil
}

// iamVisibleToCaller reports whether an entity owned by ownerTenant belongs in
// a listing the caller asked for: its own, plus the deployment-wide ones.
func iamVisibleToCaller(caller *auth.User, ownerTenant string) bool {
	if caller == nil {
		return false
	}
	return caller.TenantID == "" || ownerTenant == "" || ownerTenant == caller.TenantID
}

// iamScopeRefusal is why the caller may not use, with scope, the entity of
// kind named name that belongs to entityTenant, or nil. A tenant uses its own
// entities and reads the deployment's; one of another tenant answers as if it
// did not exist, the way AWS answers for an entity of another account.
func iamScopeRefusal(caller *auth.User, entityTenant string, scope iamScope, kind, name string) error {
	switch {
	case caller.TenantID == "", entityTenant == caller.TenantID:
		return nil
	case entityTenant == "" && scope == iamRead:
		return nil
	case entityTenant == "":
		return fmt.Errorf("%w: %s %q belongs to the deployment", auth.ErrAccessDenied, kind, name)
	}
	return fmt.Errorf("%w: %s %q", auth.ErrIAMNoSuchEntity, kind, name)
}

// iamRoleForCaller resolves RoleName within the caller's namespace. A role of
// another tenant answers as if it did not exist, the way AWS answers for an
// entity of another account.
func (s *Server) iamRoleForCaller(r *http.Request, im auth.IAMManager, caller *auth.User, name string, scope iamScope) (*auth.IAMRole, error) {
	if caller == nil {
		return nil, auth.ErrAccessDenied
	}
	role, err := im.GetIAMRole(r.Context(), name)
	if err != nil {
		return nil, err
	}
	if err := iamScopeRefusal(caller, role.TenantID, scope, "role", name); err != nil {
		return nil, err
	}
	return role, nil
}

// iamUserOfRequest is the user an IAM request names in UserName, or the
// caller when it names none, as AWS does.
func (s *Server) iamUserOfRequest(r *http.Request, im auth.IAMManager, caller *auth.User) (*auth.User, error) {
	userName := r.PostForm.Get("UserName")
	if userName == "" {
		userName = caller.Username
	}
	return s.iamGetUserForCaller(r, im, caller, userName)
}

func (s *Server) iamGetUserForCaller(r *http.Request, im auth.IAMManager, caller *auth.User, userName string) (*auth.User, error) {
	if caller == nil {
		return nil, auth.ErrAccessDenied
	}
	user, err := im.GetIAMUser(r.Context(), userName)
	if err != nil {
		return nil, err
	}
	// As in AWS, a user of another tenant does not exist here: answered as a
	// name nobody has, so that no name of another tenant can be found out.
	if !callerReaches(caller, user) {
		return nil, fmt.Errorf("%w: user %q", auth.ErrIAMNoSuchEntity, userName)
	}
	return user, nil
}

// callerReaches reports whether an IAM caller reaches user: any as a global
// administrator, a user of its tenant otherwise.
func callerReaches(caller, user *auth.User) bool {
	return caller.TenantID == "" || user.TenantID == caller.TenantID
}

// iamPolicyFromRequest resolves the policy an action names, accepting either
// PolicyArn (what AWS sends) or PolicyName (what a person typing by hand sends),
// within what the caller's tenant may reach.
func (s *Server) iamPolicyFromRequest(r *http.Request, im auth.IAMManager, caller *auth.User, scope iamScope) (*auth.IAMPolicy, error) {
	name := r.PostForm.Get("PolicyName")
	if arn := r.PostForm.Get("PolicyArn"); arn != "" {
		parsed, err := iamPolicyNameFromARN(arn)
		if err != nil {
			return nil, err
		}
		name = parsed
	}
	if name == "" {
		return nil, auth.ErrIAMInvalidInput
	}
	return s.iamPolicyForCaller(r, im, caller, name, scope)
}

// iamPolicyForCaller resolves a managed policy within the caller's namespace.
// The deployment-wide policies — the built-in ones among them — are attachable
// by every tenant, so they read; only a global administrator changes them.
func (s *Server) iamPolicyForCaller(r *http.Request, im auth.IAMManager, caller *auth.User, name string, scope iamScope) (*auth.IAMPolicy, error) {
	if caller == nil {
		return nil, auth.ErrAccessDenied
	}
	policy, err := im.GetIAMPolicy(r.Context(), name)
	if err != nil {
		return nil, err
	}
	if err := iamScopeRefusal(caller, policy.TenantID, scope, "policy", name); err != nil {
		return nil, err
	}
	return policy, nil
}

// iamRefuseBeyondCaller answers AccessDenied when documents grant what the
// caller does not hold, and reports whether it did.
func (s *Server) iamRefuseBeyondCaller(w http.ResponseWriter, r *http.Request, documents ...string) bool {
	action := s.grantBeyondCaller(r, documents)
	if action == "" {
		return false
	}
	writeIAMError(w, r, http.StatusForbidden, "AccessDenied", "You cannot grant "+action+": you do not hold it yourself.")
	return true
}

func iamPolicyNameFromARN(arn string) (string, error) {
	if arn == "" {
		return "", auth.ErrIAMInvalidInput
	}
	resourceType, name, err := auth.ParseIAMARN(arn)
	if err != nil {
		return "", err
	}
	if resourceType != "policy" {
		return "", auth.ErrIAMInvalidInput
	}
	return name, nil
}

func iamPolicyDocOf(p *auth.IAMPolicy, attachments int) *iamPolicyDoc {
	return &iamPolicyDoc{
		PolicyName:       p.Name,
		PolicyID:         p.Name,
		Arn:              p.ARN,
		Path:             p.Path,
		DefaultVersionID: p.DefaultVersionID,
		AttachmentCount:  attachments,
		IsAttachable:     true,
		Description:      p.Description,
		CreateDate:       iamTime(p.CreatedAt),
		UpdateDate:       iamTime(p.UpdatedAt),
	}
}

func iamPolicyVersionDocOf(v *auth.IAMPolicyVersion) *iamPolicyVersionDoc {
	return &iamPolicyVersionDoc{
		Document:         v.Document,
		VersionID:        v.VersionID,
		IsDefaultVersion: v.IsDefault,
		CreateDate:       iamTime(v.CreatedAt),
	}
}

func iamRoleDocOf(role *auth.IAMRole) *iamRoleDoc {
	return &iamRoleDoc{
		Path:                     role.Path,
		RoleName:                 role.Name,
		RoleID:                   role.Name,
		Arn:                      role.ARN,
		AssumeRolePolicyDocument: role.AssumeRolePolicy,
		MaxSessionDuration:       role.MaxSessionDuration,
		Description:              role.Description,
		CreateDate:               iamTime(role.CreatedAt),
	}
}

// iamPathOf reads back the organisational path stored when the identity was
// created. Console users have none, so they report the root.
func iamPathOf(user *auth.User) string {
	if user.Metadata != nil {
		if path := user.Metadata["iam_path"]; path != "" {
			return path
		}
	}
	return "/"
}

func iamTime(unix int64) string {
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}

func (s *Server) auditIAMDenial(r *http.Request, action, reason string) {
	logrus.WithFields(logrus.Fields{"iam_action": action, "reason": reason}).
		Warn("IAM request denied")
}

// --- response writing ---

// writeIAMXML wraps a single result document in the envelope for its action.
func writeIAMXML(w http.ResponseWriter, r *http.Request, action string, result interface{}) {
	type wrapper struct {
		XMLName xml.Name
		Value   interface{}
	}
	writeIAMResult(w, r, action, &wrapper{
		XMLName: xml.Name{Local: action + "Result"},
		Value:   result,
	})
}

func writeIAMEmpty(w http.ResponseWriter, r *http.Request, action string) {
	writeIAMResult(w, r, action, &iamEmptyResult{XMLName: xml.Name{Local: action + "Result"}})
}

// writeIAMResult emits the full <ActionResponse> envelope. The result value
// carries its own element name, so one envelope serves every action.
func writeIAMResult(w http.ResponseWriter, r *http.Request, action string, result interface{}) {
	resp := &iamResponse{
		XMLName:  xml.Name{Local: action + "Response"},
		Xmlns:    iamXMLNamespace,
		Result:   result,
		Metadata: iamResponseMetadata{RequestID: requestIDOf(r)},
	}

	body, err := xml.Marshal(resp)
	if err != nil {
		writeIAMError(w, r, http.StatusInternalServerError, "ServiceFailure", "Failed to encode the response.")
		return
	}

	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(body)
}

// writeIAMErrorFor maps an internal error to the AWS IAM error code a client
func writeIAMErrorFor(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrIAMNoSuchEntity):
		writeIAMError(w, r, http.StatusNotFound, "NoSuchEntity", err.Error())
	case errors.Is(err, auth.ErrIAMEntityExists):
		writeIAMError(w, r, http.StatusConflict, "EntityAlreadyExists", err.Error())
	case errors.Is(err, auth.ErrIAMLimitExceeded):
		writeIAMError(w, r, http.StatusConflict, "LimitExceeded", err.Error())
	case errors.Is(err, auth.ErrIAMDeleteConflict):
		writeIAMError(w, r, http.StatusConflict, "DeleteConflict", err.Error())
	case errors.Is(err, auth.ErrIAMInvalidInput):
		writeIAMError(w, r, http.StatusBadRequest, "InvalidInput", err.Error())
	case errors.Is(err, auth.ErrAccessDenied):
		writeIAMError(w, r, http.StatusForbidden, "AccessDenied", "Access denied.")
	default:
		writeIAMError(w, r, http.StatusInternalServerError, "ServiceFailure", err.Error())
	}
}

func writeIAMError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	resp := &iamErrorResponse{Xmlns: iamXMLNamespace, RequestID: requestIDOf(r)}
	resp.Error.Type = "Sender"
	if status >= 500 {
		resp.Error.Type = "Receiver"
	}
	resp.Error.Code = code
	resp.Error.Message = message

	body, err := xml.Marshal(resp)
	if err != nil {
		http.Error(w, message, status)
		return
	}

	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(body)
}
