package nacos

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/utils/xconv"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
)

// nacosMetadataLimit is the default total length limit of instance metadata keys and values
// enforced by Nacos 2.3.0+. Older versions do not enforce it.
const nacosMetadataLimit = 1024

// parseInstances parses a service instance list.
//
// Instances with invalid metadata are logged and skipped. An error is returned only when every
// healthy instance fails to parse, so that callers keep the previous snapshot instead of clearing
// the routing table.
func parseInstances(serviceName string, instances []model.Instance) ([]*registry.ServiceInstance, error) {
	var (
		total    int
		failed   int
		services = make([]*registry.ServiceInstance, 0, len(instances))
	)

	for _, instance := range instances {
		if !instance.Healthy || !instance.Enable || !(instance.Weight > 0) {
			continue
		}

		total++

		ins, err := parseInstance(instance)
		if err == nil && ins.Name != serviceName {
			err = fmt.Errorf("expected Nacos service %q, got %q", serviceName, ins.Name)
		}
		if err != nil {
			failed++

			log.Warnf("instance parse failed, insID: %s kind: %s name: %s endpoint: %s err: %v",
				instance.Metadata[metaFieldID], instance.Metadata[metaFieldKind],
				instance.Metadata[metaFieldName], instance.Metadata[metaFieldEndpoint], err)
			continue
		}

		services = append(services, ins)
	}

	if total > 0 && failed == total {
		return nil, errors.ErrAllInstancesParseFailed
	}

	return services, nil
}

// instanceAddress checks the routing metadata shared by registration and
// discovery. A healthy SDK host alone is not a routable Due instance.
func instanceAddress(ins *registry.ServiceInstance) (string, uint64, error) {
	if ins == nil || strings.TrimSpace(ins.ID) == "" || strings.TrimSpace(ins.Name) == "" ||
		strings.TrimSpace(ins.Kind) == "" || strings.TrimSpace(ins.State) == "" {
		return "", 0, errors.New("missing Nacos instance id, name, kind or state")
	}
	// Only Due's built-in service names impose a kind and state vocabulary.
	switch ins.Name {
	case cluster.Gate.String(), cluster.Node.String(), cluster.Mesh.String(), cluster.Master.String():
		if ins.Kind != ins.Name {
			return "", 0, fmt.Errorf("unexpected kind %q for service %q", ins.Kind, ins.Name)
		}
		switch ins.State {
		case cluster.Work.String(), cluster.Busy.String(), cluster.Hang.String(), cluster.Shut.String():
		default:
			return "", 0, fmt.Errorf("invalid state %q for service %q", ins.State, ins.Name)
		}
	}
	raw, err := url.Parse(ins.Endpoint)
	if err != nil || raw.Scheme == "" || raw.User != nil {
		return "", 0, errors.New("invalid Nacos instance endpoint")
	}
	host, p, err := net.SplitHostPort(raw.Host)
	if err != nil || host == "" {
		return "", 0, errors.New("invalid Nacos instance host or port")
	}
	port, err := strconv.ParseUint(p, 10, 16)
	if err != nil || port == 0 {
		return "", 0, fmt.Errorf("invalid Nacos instance port %q", p)
	}
	return host, port, nil
}

// parseInstance parses one service instance.
func parseInstance(instance model.Instance) (*registry.ServiceInstance, error) {
	ins := &registry.ServiceInstance{}
	ins.ID = instance.Metadata[metaFieldID]
	ins.Name = instance.Metadata[metaFieldName]
	ins.Kind = instance.Metadata[metaFieldKind]
	ins.Alias = instance.Metadata[metaFieldAlias]
	ins.State = instance.Metadata[metaFieldState]
	ins.Endpoint = instance.Metadata[metaFieldEndpoint]
	if _, _, err := instanceAddress(ins); err != nil {
		return nil, err
	}
	ins.Routes = make([]registry.Route, 0)
	ins.Events = make([]int, 0)
	ins.Services = make([]string, 0)
	ins.Weight = int(math.Ceil(instance.Weight))
	ins.Metadata = make(map[string]string)

	if v := instance.Metadata[metaFieldRoutes]; v != "" {
		routes, err := unmarshalRoutes(v)
		if err != nil {
			return nil, err
		}

		ins.Routes = routes
	}

	if v := instance.Metadata[metaFieldEvents]; v != "" {
		if err := json.Unmarshal([]byte(v), &ins.Events); err != nil {
			return nil, err
		}
	}

	if v := instance.Metadata[metaFieldServices]; v != "" {
		if err := json.Unmarshal([]byte(v), &ins.Services); err != nil {
			return nil, err
		}
	}

	if v := instance.Metadata[metaFieldMetadata]; v != "" {
		if err := json.Unmarshal([]byte(v), &ins.Metadata); err != nil {
			return nil, err
		}
	}

	return ins, nil
}

// parseServerConfig parses one server address, prepending http when no scheme is present, so that
// the address list accepts the same forms as the config source.
func parseServerConfig(addr string) (constant.ServerConfig, error) {
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}

	raw, err := url.Parse(addr)
	if err != nil {
		return constant.ServerConfig{}, err
	}

	host, port, err := net.SplitHostPort(raw.Host)
	if err != nil {
		return constant.ServerConfig{}, err
	}

	return constant.ServerConfig{
		Scheme:      raw.Scheme,
		ContextPath: raw.Path,
		IpAddr:      host,
		Port:        xconv.Uint64(port),
	}, nil
}

// metadataSize returns the total length of all metadata keys and values.
func metadataSize(metadata map[string]string) int {
	size := 0

	for key, value := range metadata {
		size += len(key) + len(value)
	}

	return size
}
