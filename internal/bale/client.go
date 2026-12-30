package bale

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/wrapperspb"

	baleserver "github.com/TinyLittleWheatley/balerss/gen/ai/bale/server"
	balecommon "github.com/TinyLittleWheatley/balerss/gen/bale/common"
	groupsv1 "github.com/TinyLittleWheatley/balerss/gen/bale/groups/v1"
	messagingv2 "github.com/TinyLittleWheatley/balerss/gen/bale/messaging/v2"
	usersv1 "github.com/TinyLittleWheatley/balerss/gen/bale/users/v1"
)

const (
	PeerTypePrivate int32 = 1
	PeerTypeGroup   int32 = 2

	ListLoadModeForward  int32 = 1
	ListLoadModeBackward int32 = 2

	defaultPeerCacheTTL = 10 * time.Minute
	defaultUserCacheTTL = 30 * time.Minute
	maxPageSize         = 100
)

// ErrPeerNotFound is returned when a peer ID cannot be resolved as a group or user.
var ErrPeerNotFound = errors.New("bale peer not found")

// PeerInfo holds resolved metadata about a Bale chat peer (user, bot, group, or channel).
type PeerInfo struct {
	ID         int32
	Type       int32 // PeerTypePrivate (1) or PeerTypeGroup (2)
	AccessHash int64
	Title      string
	Nick       string
	About      string
	GroupType  int32
	IsBot      bool
}

// UserSummary holds display information for a message sender.
type UserSummary struct {
	ID   int32
	Name string
	Nick string
}

// ChatHistory holds a resolved peer, its recent messages (newest first), and resolved sender metadata.
type ChatHistory struct {
	Peer     PeerInfo
	Messages []*balecommon.Pin
	Users    map[int32]UserSummary
}

type cachedPeer struct {
	info      PeerInfo
	expiresAt time.Time
}

type cachedUser struct {
	summary   UserSummary
	expiresAt time.Time
}

// Client is a high-level Bale API client backed by a WebSocket Conn.
type Client struct {
	conn      *Conn
	groups    groupsv1.GroupsClient
	users     usersv1.UsersClient
	messaging messagingv2.MessagingClient
	files     baleserver.FilesClient

	peerMu    sync.RWMutex
	peerCache map[string]cachedPeer

	userMu    sync.RWMutex
	userCache map[int32]cachedUser
}

// NewClient creates a Bale Client using the given Config.
func NewClient(cfg Config) (*Client, error) {
	conn, err := NewConn(cfg)
	if err != nil {
		return nil, err
	}
	return NewClientFromConn(conn), nil
}

// NewClientFromConn creates a Bale Client from an existing Conn.
func NewClientFromConn(conn *Conn) *Client {
	return &Client{
		conn:      conn,
		groups:    groupsv1.NewGroupsClient(conn),
		users:     usersv1.NewUsersClient(conn),
		messaging: messagingv2.NewMessagingClient(conn),
		files:     baleserver.NewFilesClient(conn),
		peerCache: make(map[string]cachedPeer),
		userCache: make(map[int32]cachedUser),
	}
}

// Close closes the underlying Bale WebSocket connection.
func (c *Client) Close() error {
	return c.conn.Close()
}

// ResolvePeer resolves a Bale numeric ID to a PeerInfo.
// peerHint may be "", "auto", "user", "private", "group", or "channel".
func (c *Client) ResolvePeer(ctx context.Context, uid int32, peerHint string) (PeerInfo, error) {
	hint := normalizePeerHint(peerHint)
	cacheKey := fmt.Sprintf("%s:%d", hint, uid)

	if info, ok := c.getCachedPeer(cacheKey); ok {
		return info, nil
	}

	var (
		info PeerInfo
		err  error
	)

	switch hint {
	case "group":
		info, err = c.fetchGroupPeer(ctx, uid)
	case "user":
		info, err = c.fetchUserPeer(ctx, uid)
	default:
		info, err = c.resolveAutoPeer(ctx, uid)
	}
	if err != nil {
		return PeerInfo{}, err
	}

	c.setCachedPeer(cacheKey, info)
	if info.Type == PeerTypePrivate {
		c.setCachedUser(UserSummary{ID: info.ID, Name: info.Title, Nick: info.Nick})
	}
	return info, nil
}

func normalizePeerHint(hint string) string {
	switch strings.ToLower(strings.TrimSpace(hint)) {
	case "group", "channel", "supergroup":
		return "group"
	case "user", "private", "bot", "dm":
		return "user"
	default:
		return "auto"
	}
}

func (c *Client) resolveAutoPeer(ctx context.Context, uid int32) (PeerInfo, error) {
	type result struct {
		info PeerInfo
		err  error
	}

	groupCh := make(chan result, 1)
	userCh := make(chan result, 1)

	go func() {
		info, err := c.fetchGroupPeer(ctx, uid)
		groupCh <- result{info: info, err: err}
	}()
	go func() {
		info, err := c.fetchUserPeer(ctx, uid)
		userCh <- result{info: info, err: err}
	}()

	gRes := <-groupCh
	uRes := <-userCh

	if gRes.err == nil && uRes.err != nil {
		return gRes.info, nil
	}
	if uRes.err == nil && gRes.err != nil {
		return uRes.info, nil
	}
	if gRes.err == nil && uRes.err == nil {
		if gRes.info.Title != "" {
			return gRes.info, nil
		}
		return uRes.info, nil
	}

	if isNotFoundError(gRes.err) && isNotFoundError(uRes.err) {
		return PeerInfo{}, fmt.Errorf("%w: uid %d", ErrPeerNotFound, uid)
	}
	if isNotFoundError(gRes.err) {
		return PeerInfo{}, uRes.err
	}
	if isNotFoundError(uRes.err) {
		return PeerInfo{}, gRes.err
	}
	return PeerInfo{}, fmt.Errorf("resolve peer %d: group=%v; user=%v", uid, gRes.err, uRes.err)
}

func (c *Client) fetchGroupPeer(ctx context.Context, uid int32) (PeerInfo, error) {
	resp, err := c.groups.GetFullGroup(ctx, &groupsv1.GetFullGroupRequest{
		Peer: &balecommon.GroupPeer{
			GroupId:    uid,
			AccessHash: 1,
		},
	})
	if err != nil {
		return PeerInfo{}, err
	}
	fg := resp.GetFullGroup()
	if fg == nil || fg.GetId() == 0 {
		return PeerInfo{}, fmt.Errorf("%w: group %d", ErrPeerNotFound, uid)
	}
	return PeerInfo{
		ID:         fg.GetId(),
		Type:       PeerTypeGroup,
		AccessHash: fg.GetAccessHash(),
		Title:      fg.GetTitle(),
		Nick:       fg.GetNick().GetValue(),
		About:      fg.GetAbout().GetValue(),
		GroupType:  fg.GetGroupType(),
	}, nil
}

func (c *Client) fetchUserPeer(ctx context.Context, uid int32) (PeerInfo, error) {
	resp, err := c.users.GetFullUser(ctx, &usersv1.GetFullUserRequest{
		Peer: &balecommon.UserPeer{
			Uid:        uid,
			AccessHash: 1,
		},
	})
	if err != nil {
		return PeerInfo{}, err
	}
	fu := resp.GetFullUser()
	if fu == nil || fu.GetId() == 0 {
		return PeerInfo{}, fmt.Errorf("%w: user %d", ErrPeerNotFound, uid)
	}
	name := strings.TrimSpace(fu.GetLocalName().GetValue())
	if name == "" {
		name = strings.TrimSpace(fu.GetName())
	}
	return PeerInfo{
		ID:         fu.GetId(),
		Type:       PeerTypePrivate,
		AccessHash: fu.GetAccessHash(),
		Title:      name,
		Nick:       fu.GetNick().GetValue(),
		About:      fu.GetAbout().GetValue(),
		IsBot:      fu.GetIsBot().GetValue(),
	}, nil
}

// LoadChat fetches the latest messages for a chat peer (user, group, or channel).
func (c *Client) LoadChat(ctx context.Context, uid int32, peerHint string, limit int32) (*ChatHistory, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	peer, err := c.ResolvePeer(ctx, uid, peerHint)
	if err != nil {
		return nil, err
	}

	participant := &balecommon.Participant{
		Type:       peer.Type,
		Id:         peer.ID,
		AccessHash: peer.AccessHash,
	}

	var (
		allMsgs   []*balecommon.Pin
		seenKey   = make(map[string]struct{}, limit)
		usersMap  = make(map[int32]UserSummary)
		cursor    = int64(math.MaxInt64)
		remaining = limit
	)

	if peer.Type == PeerTypePrivate {
		usersMap[peer.ID] = UserSummary{ID: peer.ID, Name: peer.Title, Nick: peer.Nick}
	}

	for remaining > 0 {
		pageLimit := remaining
		if pageLimit > maxPageSize {
			pageLimit = maxPageSize
		}

		resp, err := c.messaging.LoadHistory(ctx, &messagingv2.LoadHistoryRequest{
			Peer:     participant,
			Date:     cursor,
			LoadMode: ListLoadModeBackward,
			Limit:    pageLimit,
		})
		if err != nil {
			if len(allMsgs) > 0 {
				break
			}
			return nil, fmt.Errorf("load history for uid %d: %w", uid, err)
		}

		for _, u := range resp.GetUsers() {
			summary := userSummaryFromProto(u)
			usersMap[summary.ID] = summary
			c.setCachedUser(summary)
		}

		batch := resp.GetHistory()
		if len(batch) == 0 {
			break
		}

		added := 0
		var oldestDate int64 = math.MaxInt64
		for _, m := range batch {
			key := fmt.Sprintf("%d:%d", m.GetDate(), m.GetRid())
			if _, dup := seenKey[key]; dup {
				continue
			}
			seenKey[key] = struct{}{}
			allMsgs = append(allMsgs, m)
			added++
			if d := m.GetDate(); d > 0 && d < oldestDate {
				oldestDate = d
			}
		}

		remaining = limit - int32(len(allMsgs))
		if added == 0 || int32(len(batch)) < pageLimit || oldestDate == math.MaxInt64 || oldestDate <= 1 {
			break
		}
		cursor = oldestDate - 1
	}

	c.resolveMissingUsers(ctx, allMsgs, usersMap)

	return &ChatHistory{
		Peer:     peer,
		Messages: allMsgs,
		Users:    usersMap,
	}, nil
}

// GetFileURL resolves a temporary direct download URL for a Bale FileLocation.
func (c *Client) GetFileURL(ctx context.Context, fileID, accessHash int64, storageVersion int32) (string, error) {
	loc := &balecommon.FileLocation{
		FileId:     fileID,
		AccessHash: accessHash,
	}
	if storageVersion > 0 {
		loc.FileStorageVersion = wrapperspb.Int32(storageVersion)
	}
	resp, err := c.files.GetNasimFileUrl(ctx, &baleserver.GetNasimFileUrlRequest{
		File: loc,
	})
	if err != nil {
		return "", err
	}
	u := resp.GetFileUrl().GetUrl()
	if u == "" {
		return "", errors.New("bale returned empty file url")
	}
	return u, nil
}

func (c *Client) resolveMissingUsers(ctx context.Context, msgs []*balecommon.Pin, usersMap map[int32]UserSummary) {
	missingSet := make(map[int32]struct{})
	checkUID := func(uid int32) {
		if uid == 0 {
			return
		}
		if _, ok := usersMap[uid]; ok {
			return
		}
		if cached, ok := c.getCachedUser(uid); ok {
			usersMap[uid] = cached
			return
		}
		missingSet[uid] = struct{}{}
	}

	for _, m := range msgs {
		checkUID(m.GetSenderUid())
		if q := m.GetQuotedMessage(); q != nil {
			checkUID(q.GetSenderUserId())
		}
	}

	if len(missingSet) == 0 {
		return
	}

	peers := make([]*balecommon.UserPeer, 0, len(missingSet))
	for uid := range missingSet {
		peers = append(peers, &balecommon.UserPeer{
			Uid:        uid,
			AccessHash: 1,
		})
	}

	resp, err := c.users.LoadUsers(ctx, &usersv1.LoadUsersRequest{Peers: peers})
	if err == nil {
		for _, u := range resp.GetUsers() {
			summary := userSummaryFromProto(u)
			usersMap[summary.ID] = summary
			c.setCachedUser(summary)
			delete(missingSet, summary.ID)
		}
	}

	const maxFallback = 10
	count := 0
	for uid := range missingSet {
		if count >= maxFallback || ctx.Err() != nil {
			break
		}
		count++
		if info, err := c.fetchUserPeer(ctx, uid); err == nil {
			summary := UserSummary{ID: info.ID, Name: info.Title, Nick: info.Nick}
			usersMap[summary.ID] = summary
			c.setCachedUser(summary)
		}
	}
}

func userSummaryFromProto(u *balecommon.User) UserSummary {
	name := strings.TrimSpace(u.GetLocalName().GetValue())
	if name == "" {
		name = strings.TrimSpace(u.GetName())
	}
	return UserSummary{
		ID:   u.GetId(),
		Name: name,
		Nick: u.GetNick().GetValue(),
	}
}

func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrPeerNotFound) {
		return true
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		msg := strings.ToUpper(rpcErr.Message)
		if rpcErr.Code == 5 || strings.Contains(msg, "NOT_FOUND") || strings.Contains(msg, "INVALID_PEER") {
			return true
		}
	}
	return false
}

func (c *Client) getCachedPeer(key string) (PeerInfo, bool) {
	c.peerMu.RLock()
	entry, ok := c.peerCache[key]
	c.peerMu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return PeerInfo{}, false
	}
	return entry.info, true
}

func (c *Client) setCachedPeer(key string, info PeerInfo) {
	c.peerMu.Lock()
	c.peerCache[key] = cachedPeer{
		info:      info,
		expiresAt: time.Now().Add(defaultPeerCacheTTL),
	}
	c.peerMu.Unlock()
}

func (c *Client) getCachedUser(uid int32) (UserSummary, bool) {
	c.userMu.RLock()
	entry, ok := c.userCache[uid]
	c.userMu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return UserSummary{}, false
	}
	return entry.summary, true
}

func (c *Client) setCachedUser(summary UserSummary) {
	if summary.ID == 0 {
		return
	}
	c.userMu.Lock()
	c.userCache[summary.ID] = cachedUser{
		summary:   summary,
		expiresAt: time.Now().Add(defaultUserCacheTTL),
	}
	c.userMu.Unlock()
}
