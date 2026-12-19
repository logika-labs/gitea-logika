// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package ldap

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"gitea.dev/modules/container"
	"gitea.dev/modules/log"

	"github.com/go-ldap/ldap/v3"
)

// SearchResult : user data
type SearchResult struct {
	Username     string   // Username
	Name         string   // Name
	Surname      string   // Surname
	Mail         string   // E-mail address
	SSHPublicKey []string // SSH Public Key
	IsAdmin      bool     // if user is administrator
	IsRestricted bool     // if user is restricted
	LowerName    string   // LowerName
	Avatar       []byte
	Groups       container.Set[string]
}

// searchTrace is what a sign-in search saw, for the caller's event
type searchTrace struct {
	reason             string
	bindResultCode     int
	userEntries        int
	adminEntries       int
	adminSearchFailed  bool
	restrictedEntries  int
	restrictedFailed   bool
	groupsFound        int
	groupsSearchFailed bool
}

func ldapResultCode(err error) int {
	if ldapErr, ok := errors.AsType[*ldap.Error](err); ok {
		return int(ldapErr.ResultCode)
	}
	return -1
}

func (t *searchTrace) userBindFailed(err error) {
	t.bindResultCode = ldapResultCode(err)
	if t.bindResultCode == ldap.LDAPResultInvalidCredentials {
		t.reason = "refused_bad_credentials"
	} else {
		t.reason = "failed_bind_user"
	}
}

func (source *Source) sanitizedUserQuery(username string) (string, bool) {
	// See http://tools.ietf.org/search/rfc4515
	badCharacters := "\x00()*\\"
	if strings.ContainsAny(username, badCharacters) {
		log.Debug("'%s' contains invalid query characters. Aborting.", username)
		return "", false
	}

	return fmt.Sprintf(source.Filter, username), true
}

func (source *Source) sanitizedUserDN(username string) (string, bool) {
	// See http://tools.ietf.org/search/rfc4514: "special characters"
	badCharacters := "\x00()*\\,='\"#+;<>"
	if strings.ContainsAny(username, badCharacters) {
		log.Debug("'%s' contains invalid DN characters. Aborting.", username)
		return "", false
	}

	return fmt.Sprintf(source.UserDN, username), true
}

func (source *Source) sanitizedGroupFilter(group string) (string, bool) {
	// See http://tools.ietf.org/search/rfc4515
	badCharacters := "\x00*\\"
	if strings.ContainsAny(group, badCharacters) {
		log.Trace("Group filter invalid query characters: %s", group)
		return "", false
	}

	return group, true
}

func (source *Source) sanitizedGroupDN(groupDn string) (string, bool) {
	// See http://tools.ietf.org/search/rfc4514: "special characters"
	badCharacters := "\x00()*\\'\"#+;<>"
	if strings.ContainsAny(groupDn, badCharacters) || strings.HasPrefix(groupDn, " ") || strings.HasSuffix(groupDn, " ") {
		log.Trace("Group DN contains invalid query characters: %s", groupDn)
		return "", false
	}

	return groupDn, true
}

func (source *Source) findUserDN(l *ldap.Conn, name string, trace *searchTrace) (string, bool) {
	log.Trace("Search for LDAP user: %s", name)

	// A search for the user.
	userFilter, ok := source.sanitizedUserQuery(name)
	if !ok {
		trace.reason = "refused_invalid_name"
		return "", false
	}

	log.Trace("Searching for DN using filter %s and base %s", userFilter, source.UserBase)
	search := ldap.NewSearchRequest(
		source.UserBase, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0,
		false, userFilter, []string{}, nil)

	// Ensure we found a user
	sr, err := l.Search(search)
	if err != nil {
		log.Debug("Failed search using filter[%s]: %v", userFilter, err)
		trace.reason = "failed_user_search"
		return "", false
	}
	trace.userEntries = len(sr.Entries)
	if len(sr.Entries) < 1 {
		log.Debug("Failed search using filter[%s]: no entries", userFilter)
		trace.reason = "refused_user_not_found"
		return "", false
	} else if len(sr.Entries) > 1 {
		log.Debug("Filter '%s' returned more than one user.", userFilter)
		trace.reason = "refused_user_ambiguous"
		return "", false
	}

	userDN := sr.Entries[0].DN
	if userDN == "" {
		log.Error("LDAP search was successful, but found no DN!")
		trace.reason = "failed_no_dn"
		return "", false
	}

	return userDN, true
}

func dial(source *Source) (*ldap.Conn, error) {
	log.Trace("Dialing LDAP with security protocol (%v) without verifying: %v", source.SecurityProtocol, source.SkipVerify)

	tlsConfig := &tls.Config{
		ServerName:         source.Host,
		InsecureSkipVerify: source.SkipVerify,
	}

	hostPort := net.JoinHostPort(source.Host, strconv.Itoa(source.Port))
	if source.SecurityProtocol == SecurityProtocolLDAPS {
		return ldap.DialURL("ldaps://"+hostPort, ldap.DialWithTLSConfig(tlsConfig))
	}

	conn, err := ldap.DialURL("ldap://" + hostPort)
	if err != nil {
		return nil, fmt.Errorf("error during Dial: %w", err)
	}

	if source.SecurityProtocol == SecurityProtocolStartTLS {
		if err = conn.StartTLS(tlsConfig); err != nil {
			conn.Close()
			return nil, fmt.Errorf("error during StartTLS: %w", err)
		}
	}

	return conn, nil
}

func bindUser(l *ldap.Conn, userDN, passwd string) error {
	log.Trace("Binding with userDN: %s", userDN)
	err := l.Bind(userDN, passwd)
	if err != nil {
		log.Debug("LDAP auth. failed for %s, reason: %v", userDN, err)
		return err
	}
	log.Trace("Bound successfully with userDN: %s", userDN)
	return err
}

func checkAdmin(l *ldap.Conn, ls *Source, userDN string) bool {
	isAdmin, _, _ := checkAdminTraced(l, ls, userDN)
	return isAdmin
}

// checkAdminTraced also gives the entries the admin filter matched and whether the search failed
func checkAdminTraced(l *ldap.Conn, ls *Source, userDN string) (bool, int, bool) {
	if ls.AdminFilter == "" {
		return false, 0, false
	}
	log.Trace("Checking admin with filter %s and base %s", ls.AdminFilter, userDN)
	search := ldap.NewSearchRequest(
		userDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false, ls.AdminFilter,
		[]string{ls.AttributeName},
		nil)

	sr, err := l.Search(search)

	if err != nil {
		log.Error("LDAP Admin Search with filter %s for %s failed unexpectedly! (%v)", ls.AdminFilter, userDN, err)
		return false, 0, true
	} else if len(sr.Entries) < 1 {
		log.Trace("LDAP Admin Search found no matching entries.")
	} else {
		return true, len(sr.Entries), false
	}
	return false, 0, false
}

func checkRestricted(l *ldap.Conn, ls *Source, userDN string) bool {
	isRestricted, _, _ := checkRestrictedTraced(l, ls, userDN)
	return isRestricted
}

// checkRestrictedTraced also gives the entries the restricted filter matched and whether the search failed
func checkRestrictedTraced(l *ldap.Conn, ls *Source, userDN string) (bool, int, bool) {
	if ls.RestrictedFilter == "" {
		return false, 0, false
	}
	if ls.RestrictedFilter == "*" {
		return true, 0, false
	}
	log.Trace("Checking restricted with filter %s and base %s", ls.RestrictedFilter, userDN)
	search := ldap.NewSearchRequest(
		userDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false, ls.RestrictedFilter,
		[]string{ls.AttributeName},
		nil)

	sr, err := l.Search(search)

	if err != nil {
		log.Error("LDAP Restrictred Search with filter %s for %s failed unexpectedly! (%v)", ls.RestrictedFilter, userDN, err)
		return false, 0, true
	} else if len(sr.Entries) < 1 {
		log.Trace("LDAP Restricted Search found no matching entries.")
	} else {
		return true, len(sr.Entries), false
	}
	return false, 0, false
}

// List all group memberships of a user
func (source *Source) listLdapGroupMemberships(l *ldap.Conn, uid string, applyGroupFilter bool) container.Set[string] {
	groups, _ := source.listLdapGroupMembershipsTraced(l, uid, applyGroupFilter)
	return groups
}

// listLdapGroupMembershipsTraced also tells whether the groups could not be searched
func (source *Source) listLdapGroupMembershipsTraced(l *ldap.Conn, uid string, applyGroupFilter bool) (container.Set[string], bool) {
	ldapGroups := make(container.Set[string])

	groupFilter, ok := source.sanitizedGroupFilter(source.GroupFilter)
	if !ok {
		return ldapGroups, true
	}

	groupDN, ok := source.sanitizedGroupDN(source.GroupDN)
	if !ok {
		return ldapGroups, true
	}

	var searchFilter string
	if applyGroupFilter && groupFilter != "" {
		searchFilter = fmt.Sprintf("(&(%s)(%s=%s))", groupFilter, source.GroupMemberUID, ldap.EscapeFilter(uid))
	} else {
		searchFilter = fmt.Sprintf("(%s=%s)", source.GroupMemberUID, ldap.EscapeFilter(uid))
	}
	result, err := l.Search(ldap.NewSearchRequest(
		groupDN,
		ldap.ScopeWholeSubtree,
		ldap.NeverDerefAliases,
		0,
		0,
		false,
		searchFilter,
		[]string{},
		nil,
	))
	if err != nil {
		log.Error("Failed group search in LDAP with filter [%s]: %v", searchFilter, err)
		return ldapGroups, true
	}

	for _, entry := range result.Entries {
		if entry.DN == "" {
			log.Error("LDAP search was successful, but found no DN!")
			continue
		}
		ldapGroups.Add(entry.DN)
	}

	return ldapGroups, false
}

func (source *Source) getUserAttributeListedInGroup(entry *ldap.Entry) string {
	if strings.EqualFold(source.UserUID, "dn") {
		return entry.DN
	}

	return entry.GetAttributeValue(source.UserUID)
}

// SearchEntry : search an LDAP source if an entry (name, passwd) is valid and in the specific filter
func (source *Source) SearchEntry(name, passwd string, directBind bool) *SearchResult {
	sr, _ := source.searchEntryTraced(name, passwd, directBind)
	return sr
}

func (source *Source) searchEntryTraced(name, passwd string, directBind bool) (*SearchResult, *searchTrace) {
	if MockedSearchEntry != nil {
		sr := MockedSearchEntry(source, name, passwd, directBind)
		trace := &searchTrace{reason: "found", userEntries: -1, adminEntries: -1, restrictedEntries: -1, groupsFound: -1}
		if sr == nil {
			trace.reason = "refused_user_not_found"
		}
		return sr, trace
	}
	return realSearchEntry(source, name, passwd, directBind)
}

var MockedSearchEntry func(source *Source, name, passwd string, directBind bool) *SearchResult

func realSearchEntry(source *Source, name, passwd string, directBind bool) (*SearchResult, *searchTrace) {
	trace := &searchTrace{reason: "failed", userEntries: -1, adminEntries: -1, restrictedEntries: -1, groupsFound: -1}
	// See https://tools.ietf.org/search/rfc4513#section-5.1.2
	if passwd == "" {
		log.Debug("Auth. failed for %s, password cannot be empty", name)
		trace.reason = "refused_empty_password"
		return nil, trace
	}
	l, err := dial(source)
	if err != nil {
		log.Error("LDAP Connect error, %s:%v", source.Host, err)
		source.Enabled = false
		trace.reason = "failed_dial"
		return nil, trace
	}
	defer l.Close()

	var userDN string
	if directBind {
		log.Trace("LDAP will bind directly via UserDN template: %s", source.UserDN)

		var ok bool
		userDN, ok = source.sanitizedUserDN(name)

		if !ok {
			trace.reason = "refused_invalid_name"
			return nil, trace
		}

		err = bindUser(l, userDN, passwd)
		if err != nil {
			trace.userBindFailed(err)
			return nil, trace
		}

		if source.UserBase != "" {
			// not everyone has a CN compatible with input name so we need to find
			// the real userDN in that case

			userDN, ok = source.findUserDN(l, name, trace)
			if !ok {
				return nil, trace
			}
		}
	} else {
		log.Trace("LDAP will use BindDN.")

		var found bool

		if source.BindDN != "" && source.BindPassword != "" {
			err := l.Bind(source.BindDN, source.BindPassword)
			if err != nil {
				log.Debug("Failed to bind as BindDN[%s]: %v", source.BindDN, err)
				trace.bindResultCode = ldapResultCode(err)
				trace.reason = "failed_bind_dn"
				return nil, trace
			}
			log.Trace("Bound as BindDN %s", source.BindDN)
		} else {
			log.Trace("Proceeding with anonymous LDAP search.")
		}

		userDN, found = source.findUserDN(l, name, trace)
		if !found {
			return nil, trace
		}
	}

	if !source.AttributesInBind {
		// binds user (checking password) before looking-up attributes in user context
		err = bindUser(l, userDN, passwd)
		if err != nil {
			trace.userBindFailed(err)
			return nil, trace
		}
	}

	userFilter, ok := source.sanitizedUserQuery(name)
	if !ok {
		trace.reason = "refused_invalid_name"
		return nil, trace
	}

	isAttributeSSHPublicKeySet := strings.TrimSpace(source.AttributeSSHPublicKey) != ""
	isAttributeAvatarSet := strings.TrimSpace(source.AttributeAvatar) != ""

	attribs := []string{source.AttributeUsername, source.AttributeName, source.AttributeSurname, source.AttributeMail}
	if strings.TrimSpace(source.UserUID) != "" {
		attribs = append(attribs, source.UserUID)
	}
	if isAttributeSSHPublicKeySet {
		attribs = append(attribs, source.AttributeSSHPublicKey)
	}
	if isAttributeAvatarSet {
		attribs = append(attribs, source.AttributeAvatar)
	}

	log.Trace("Fetching attributes '%v', '%v', '%v', '%v', '%v', '%v', '%v' with filter '%s' and base '%s'", source.AttributeUsername, source.AttributeName, source.AttributeSurname, source.AttributeMail, source.AttributeSSHPublicKey, source.AttributeAvatar, source.UserUID, userFilter, userDN)
	search := ldap.NewSearchRequest(
		userDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false, userFilter,
		attribs, nil)

	sr, err := l.Search(search)
	if err != nil {
		log.Error("LDAP Search failed unexpectedly! (%v)", err)
		trace.reason = "failed_user_search"
		return nil, trace
	} else if len(sr.Entries) < 1 {
		trace.userEntries = 0
		if directBind {
			log.Trace("User filter inhibited user login.")
			trace.reason = "refused_filter_inhibited"
		} else {
			log.Trace("LDAP Search found no matching entries.")
			trace.reason = "refused_user_not_found"
		}

		return nil, trace
	}
	trace.userEntries = len(sr.Entries)

	var sshPublicKey []string
	var Avatar []byte

	username := sr.Entries[0].GetAttributeValue(source.AttributeUsername)
	firstname := sr.Entries[0].GetAttributeValue(source.AttributeName)
	surname := sr.Entries[0].GetAttributeValue(source.AttributeSurname)
	mail := sr.Entries[0].GetAttributeValue(source.AttributeMail)

	if isAttributeSSHPublicKeySet {
		sshPublicKey = sr.Entries[0].GetAttributeValues(source.AttributeSSHPublicKey)
	}

	isAdmin, adminEntries, adminFailed := checkAdminTraced(l, source, userDN)
	trace.adminEntries, trace.adminSearchFailed = adminEntries, adminFailed

	var isRestricted bool
	trace.restrictedEntries = 0
	if !isAdmin {
		isRestricted, trace.restrictedEntries, trace.restrictedFailed = checkRestrictedTraced(l, source, userDN)
	}

	if isAttributeAvatarSet {
		Avatar = sr.Entries[0].GetRawAttributeValue(source.AttributeAvatar)
	}

	// Check group membership
	var usersLdapGroups container.Set[string]
	if source.GroupsEnabled {
		userAttributeListedInGroup := source.getUserAttributeListedInGroup(sr.Entries[0])
		usersLdapGroups, trace.groupsSearchFailed = source.listLdapGroupMembershipsTraced(l, userAttributeListedInGroup, true)
		trace.groupsFound = len(usersLdapGroups)

		if source.GroupFilter != "" && len(usersLdapGroups) == 0 {
			trace.reason = "refused_not_in_groups"
			return nil, trace
		}
	}

	if !directBind && source.AttributesInBind {
		// binds user (checking password) after looking-up attributes in BindDN context
		err = bindUser(l, userDN, passwd)
		if err != nil {
			trace.userBindFailed(err)
			return nil, trace
		}
	}

	trace.reason = "found"
	return &SearchResult{
		LowerName:    strings.ToLower(username),
		Username:     username,
		Name:         firstname,
		Surname:      surname,
		Mail:         mail,
		SSHPublicKey: sshPublicKey,
		IsAdmin:      isAdmin,
		IsRestricted: isRestricted,
		Avatar:       Avatar,
		Groups:       usersLdapGroups,
	}, trace
}

// UsePagedSearch returns if need to use paged search
func (source *Source) UsePagedSearch() bool {
	return source.SearchPageSize > 0
}

// SearchEntries : search an LDAP source for all users matching userFilter
func (source *Source) SearchEntries() ([]*SearchResult, error) {
	l, err := dial(source)
	if err != nil {
		log.Error("LDAP Connect error, %s:%v", source.Host, err)
		source.Enabled = false
		return nil, err
	}
	defer l.Close()

	if source.BindDN != "" && source.BindPassword != "" {
		err := l.Bind(source.BindDN, source.BindPassword)
		if err != nil {
			log.Debug("Failed to bind as BindDN[%s]: %v", source.BindDN, err)
			return nil, err
		}
		log.Trace("Bound as BindDN %s", source.BindDN)
	} else {
		log.Trace("Proceeding with anonymous LDAP search.")
	}

	userFilter := fmt.Sprintf(source.Filter, "*")

	isAttributeSSHPublicKeySet := strings.TrimSpace(source.AttributeSSHPublicKey) != ""
	isAttributeAvatarSet := strings.TrimSpace(source.AttributeAvatar) != ""

	attribs := []string{source.AttributeUsername, source.AttributeName, source.AttributeSurname, source.AttributeMail, source.UserUID}
	if isAttributeSSHPublicKeySet {
		attribs = append(attribs, source.AttributeSSHPublicKey)
	}
	if isAttributeAvatarSet {
		attribs = append(attribs, source.AttributeAvatar)
	}

	log.Trace("Fetching attributes '%v', '%v', '%v', '%v', '%v', '%v' with filter %s and base %s", source.AttributeUsername, source.AttributeName, source.AttributeSurname, source.AttributeMail, source.AttributeSSHPublicKey, source.AttributeAvatar, userFilter, source.UserBase)
	search := ldap.NewSearchRequest(
		source.UserBase, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false, userFilter,
		attribs, nil)

	var sr *ldap.SearchResult
	if source.UsePagedSearch() {
		sr, err = l.SearchWithPaging(search, source.SearchPageSize)
	} else {
		sr, err = l.Search(search)
	}
	if err != nil {
		log.Error("LDAP Search failed unexpectedly! (%v)", err)
		return nil, err
	}

	result := make([]*SearchResult, 0, len(sr.Entries))

	for _, v := range sr.Entries {
		var usersLdapGroups container.Set[string]
		if source.GroupsEnabled {
			userAttributeListedInGroup := source.getUserAttributeListedInGroup(v)

			if source.GroupFilter != "" {
				usersLdapGroups = source.listLdapGroupMemberships(l, userAttributeListedInGroup, true)
				if len(usersLdapGroups) == 0 {
					continue
				}
			}

			if source.GroupTeamMap != "" || source.GroupTeamMapRemoval {
				usersLdapGroups = source.listLdapGroupMemberships(l, userAttributeListedInGroup, false)
			}
		}

		user := &SearchResult{
			Username: v.GetAttributeValue(source.AttributeUsername),
			Name:     v.GetAttributeValue(source.AttributeName),
			Surname:  v.GetAttributeValue(source.AttributeSurname),
			Mail:     v.GetAttributeValue(source.AttributeMail),
			IsAdmin:  checkAdmin(l, source, v.DN),
			Groups:   usersLdapGroups,
		}

		if !user.IsAdmin {
			user.IsRestricted = checkRestricted(l, source, v.DN)
		}

		if isAttributeSSHPublicKeySet {
			user.SSHPublicKey = v.GetAttributeValues(source.AttributeSSHPublicKey)
		}

		if isAttributeAvatarSet {
			user.Avatar = v.GetRawAttributeValue(source.AttributeAvatar)
		}

		user.LowerName = strings.ToLower(user.Username)

		result = append(result, user)
	}

	return result, nil
}
