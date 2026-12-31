package main

import (
	"ThroneCore/gen"
	"ThroneCore/internal/boxbox"
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/service"
)

// Both protocols spell their terminal failure the same way.
const vpnStateError = adapter.VPNStateError

// sing-openvpn and sing-openconnect both export ErrAuthenticationFailed with this text.
const vpnAuthFailureText = "authentication failed"

// Openconnect has no kind of its own; these stand in for the two shapes it raises.
const (
	vpnChallengeKindForm    = "form"
	vpnChallengeKindBrowser = "browser"
)

type vpnEndpoint struct {
	updated  func() <-chan struct{}
	snapshot func() *gen.VPNEndpointStatus
}

func prefixStrings(prefixes []netip.Prefix) []string {
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		out = append(out, prefix.String())
	}
	return out
}

func addrStrings(addrs []netip.Addr) []string {
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, addr.String())
	}
	return out
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// Whole-segment match: keeps "tls-crypt-v2 client key authentication failed" out.
func vpnErrorIsAuthFailure(text string) bool {
	for _, joined := range strings.Split(text, " | ") {
		for _, segment := range strings.Split(joined, ": ") {
			if strings.TrimLeft(segment, "(") == vpnAuthFailureText {
				return true
			}
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func vpnChallengeToProto(tag, protocol string, challenge *adapter.VPNAuthChallenge) *gen.VPNChallenge {
	out := &gen.VPNChallenge{
		EndpointTag: To(tag),
		Id:          To(challenge.ID),
		Banner:      To(challenge.Banner), Username: To(challenge.Username), Deadline: To(unixOrZero(challenge.Deadline)),
		Message: To(challenge.Message),
		Error:   To(challenge.Error),
	}
	switch {
	case challenge.Browser != nil:
		out.Kind = To(vpnChallengeKindBrowser)
		out.Url = To(challenge.Browser.URL)
		if challenge.Browser.URL == "" && challenge.Browser.Cookies != nil {
			out.Url = To(challenge.Browser.Cookies.FinalURL)
		}
	case challenge.Links != nil && len(challenge.Links.URLs) > 0:
		out.Kind = To("open-url")
		out.Url = To(challenge.Links.URLs[0].URL)
	case protocol == C.VPNOpenVPN && challenge.Form == nil:
		out.Kind = To("message")
	case protocol == C.VPNOpenVPN:
		out.Kind = To("secret")
		for _, field := range challenge.Form.Fields {
			switch field.SubmissionKey {
			case C.VPNFieldUsername:
				out.Kind = To("credentials")
				out.Username = To(field.Value)
			case C.VPNFieldSecret:
				out.Echo = To(field.Kind == C.VPNFieldKindText)
				out.Message = To(firstNonEmpty(challenge.Message, field.Label))
			}
		}
	case challenge.Form != nil:
		out.Kind = To(vpnChallengeKindForm)
		out.Fields = make([]*gen.VPNChallengeField, 0, len(challenge.Form.Fields))
		for _, field := range challenge.Form.Fields {
			mapped := &gen.VPNChallengeField{
				SubmissionKey: To(field.SubmissionKey),
				Name:          To(field.Name),
				Label:         To(field.Label),
				Kind:          To(field.Kind),
				Value:         To(field.Value),
			}
			for _, choice := range field.Options {
				mapped.Options = append(mapped.Options, &gen.VPNChallengeChoice{
					Value: To(choice.Value),
					Label: To(choice.Label),
				})
			}
			out.Fields = append(out.Fields, mapped)
		}
	}
	return out
}

func vpnStatusToProto(tag string, status adapter.VPNStatus) *gen.VPNEndpointStatus {
	out := &gen.VPNEndpointStatus{
		Tag:        To(tag),
		State:      To(status.State()),
		Error:      To(status.Error),
		Connected:  To(status.State() == adapter.VPNStateConnected && status.TunnelInfo != nil),
		AuthFailed: To(status.State() == vpnStateError && vpnErrorIsAuthFailure(status.Error)),
	}
	if info := status.TunnelInfo; info != nil {
		out.Ipv4 = prefixStrings(info.IPv4)
		out.Ipv6 = prefixStrings(info.IPv6)
		out.Dns = addrStrings(info.DNS)
		out.Mtu = To(int32(info.MTU))
		out.ConnectedSince = To(unixOrZero(info.ConnectedSince))
		out.Server = To(info.Server)
		out.Network = To(firstNonEmpty(info.Network, info.Transport))
		out.Cipher = To(info.Cipher)
		out.Routes = prefixStrings(info.Routes)
		out.ExcludedRoutes = prefixStrings(info.ExcludedRoutes)
		out.SearchDomains = slices.Clone(info.SearchDomains)
	}
	if status.AuthChallenge != nil {
		out.Challenge = vpnChallengeToProto(tag, status.ProtocolName, status.AuthChallenge)
	}
	return out
}

func lookupEndpoint(box *boxbox.Box, tag string) (adapter.Endpoint, error) {
	if box == nil {
		return nil, errInstanceNotRunning
	}
	endpoints := service.FromContext[adapter.EndpointManager](box.Context())
	if endpoints == nil {
		return nil, E.New("nil endpoint manager")
	}
	found, loaded := endpoints.Get(tag)
	if !loaded {
		return nil, E.New("endpoint not found: " + tag)
	}
	return found, nil
}

func resolveVPNEndpoint(box *boxbox.Box, tag string) (*vpnEndpoint, error) {
	found, err := lookupEndpoint(box, tag)
	if err != nil {
		return nil, err
	}
	switch typed := found.(type) {
	case adapter.VPNEndpoint:
		return &vpnEndpoint{
			updated:  typed.StatusUpdated,
			snapshot: func() *gen.VPNEndpointStatus { return vpnStatusToProto(tag, typed.VPNStatus()) },
		}, nil
	}
	return nil, E.New("endpoint is not an openvpn/openconnect client: " + tag)
}

// A challenge parks the endpoint on a human, so it is as terminal for the wait as connected/error.
func vpnStatusSettled(status *gen.VPNEndpointStatus) bool {
	return status.GetConnected() || status.GetState() == vpnStateError || status.GetChallenge() != nil
}

func awaitVPNStatus(ctx context.Context, endpoint *vpnEndpoint, timeout time.Duration) *gen.VPNEndpointStatus {
	if timeout <= 0 {
		return endpoint.snapshot()
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		// Subscribed before the snapshot, so a change in between still wakes us.
		updated := endpoint.updated()
		status := endpoint.snapshot()
		if vpnStatusSettled(status) {
			return status
		}
		select {
		case <-updated:
		case <-deadline.C:
			return status
		case <-ctx.Done():
			return status
		}
	}
}

func vpnEndpointTags(box *boxbox.Box) []string {
	if box == nil {
		return nil
	}
	endpoints := service.FromContext[adapter.EndpointManager](box.Context())
	if endpoints == nil {
		return nil
	}
	var tags []string
	for _, found := range endpoints.Endpoints() {
		switch found.(type) {
		case adapter.VPNEndpoint:
			tags = append(tags, found.Tag())
		}
	}
	slices.Sort(tags)
	return tags
}

func collectVPNStatus(ctx context.Context, box *boxbox.Box, tags []string, timeout time.Duration) []*gen.VPNEndpointStatus {
	out := make([]*gen.VPNEndpointStatus, len(tags))
	var wg sync.WaitGroup
	for idx, tag := range tags {
		endpoint, err := resolveVPNEndpoint(box, tag)
		if err != nil {
			out[idx] = &gen.VPNEndpointStatus{Tag: To(tag), Error: To(err.Error()), Connected: To(false)}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[idx] = awaitVPNStatus(ctx, endpoint, timeout)
		}()
	}
	wg.Wait()
	return out
}

func (s *server) QueryVPNStatus(ctx context.Context, in *gen.VPNStatusRequest) (*gen.VPNStatusResponse, error) {
	timeout := time.Duration(in.GetTimeoutMs()) * time.Millisecond
	box := currentBox()
	tags := in.EndpointTags
	if len(tags) == 0 {
		tags = vpnEndpointTags(box)
	}
	return &gen.VPNStatusResponse{
		Results: collectVPNStatus(ctx, box, tags, timeout),
	}, nil
}

func vpnChallengeResult(action string, in *gen.SubmitVPNChallengeRequest, err error) *gen.ErrorResp {
	if err == nil {
		return &gen.ErrorResp{Error: To("")}
	}
	return &gen.ErrorResp{
		Error: To(E.Cause(err, action, " challenge ", in.GetChallengeId(), " on ", in.GetEndpointTag()).Error()),
	}
}

func (s *server) SubmitVPNChallenge(ctx context.Context, in *gen.SubmitVPNChallengeRequest) (*gen.ErrorResp, error) {
	found, err := lookupEndpoint(currentBox(), in.GetEndpointTag())
	if err != nil {
		return &gen.ErrorResp{Error: To(err.Error())}, nil
	}
	switch typed := found.(type) {
	case adapter.VPNAuthResponder:
		challenge := typed.VPNStatus().AuthChallenge
		if challenge != nil && challenge.ID == in.GetChallengeId() && challenge.Browser != nil {
			return &gen.ErrorResp{Error: To("browser (SSO) authentication is not supported")}, nil
		}
		values := make(map[string]string)
		for k, v := range in.GetFormValues() {
			values[k] = v
		}
		for k, v := range map[string]string{C.VPNFieldUsername: in.GetUsername(), C.VPNFieldPassword: in.GetPassword(), C.VPNFieldSecret: in.GetSecret()} {
			if v != "" {
				values[k] = v
			}
		}
		err = typed.CompleteAuthChallenge(in.GetChallengeId(), adapter.VPNAuthResponse{Form: &adapter.VPNAuthFormResponse{Values: values}})
	default:
		return &gen.ErrorResp{Error: To("endpoint is not an openvpn/openconnect client: " + in.GetEndpointTag())}, nil
	}
	return vpnChallengeResult("submit", in, err), nil
}

func (s *server) CancelVPNChallenge(ctx context.Context, in *gen.SubmitVPNChallengeRequest) (*gen.ErrorResp, error) {
	found, err := lookupEndpoint(currentBox(), in.GetEndpointTag())
	if err != nil {
		return &gen.ErrorResp{Error: To(err.Error())}, nil
	}
	switch typed := found.(type) {
	case interface{ CancelAuthChallenge(string) error }:
		err = typed.CancelAuthChallenge(in.GetChallengeId())
	default:
		return &gen.ErrorResp{Error: To("endpoint is not an openvpn/openconnect client: " + in.GetEndpointTag())}, nil
	}
	return vpnChallengeResult("cancel", in, err), nil
}
