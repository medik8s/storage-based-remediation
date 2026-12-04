package watcher

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

type NodeState struct {
	mu        sync.RWMutex
	nodes     map[string]*corev1.Node
	available bool
	epoch     uint64
	serial    uint64
	versions  map[string]uint64
	restart   chan struct{}
}

func NewNodeState() *NodeState {
	return &NodeState{nodes: map[string]*corev1.Node{}, restart: make(chan struct{}, 1)}
}

func (s *NodeState) Snapshot(name string) (*corev1.Node, uint64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	version := s.epoch
	if s.versions[name] > version {
		version = s.versions[name]
	}
	return s.nodes[name].DeepCopy(), version, s.available
}

func (s *NodeState) Invalidate() {
	s.mu.Lock()
	s.available = false
	s.serial = max(s.serial, s.epoch) + 1
	s.epoch = s.serial
	s.versions = nil
	select {
	case s.restart <- struct{}{}:
	default:
	}
	s.mu.Unlock()
}

// Synchronize marks state unavailable whenever the continuing Node watch ends.
func (s *NodeState) Synchronize(ctx context.Context, c kubernetes.Interface) {
	for ctx.Err() == nil {
		err := s.listAndWatch(ctx, c)
		s.mu.Lock()
		s.available = false
		s.serial = max(s.serial, s.epoch) + 1
		s.epoch = s.serial
		s.versions = nil
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		_ = err
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (s *NodeState) listAndWatch(ctx context.Context, c kubernetes.Interface) error {
	s.mu.Lock()
	generation := s.epoch
	select {
	case <-s.restart:
	default:
	}
	s.mu.Unlock()

	nodes, err := c.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	w, err := c.CoreV1().Nodes().Watch(ctx, metav1.ListOptions{ResourceVersion: nodes.ResourceVersion, AllowWatchBookmarks: true})
	if err != nil {
		return err
	}
	defer w.Stop()
	s.mu.Lock()
	if s.epoch != generation {
		s.mu.Unlock()
		return fmt.Errorf("Node state requires synchronization")
	}
	s.nodes = map[string]*corev1.Node{}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		s.nodes[n.Name] = n.DeepCopy()
	}
	s.available = true
	s.serial = max(s.serial, s.epoch) + 1
	s.epoch = s.serial
	s.versions = nil
	s.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.restart:
			return fmt.Errorf("Node state requires synchronization")
		case event, ok := <-w.ResultChan():
			if !ok || event.Type == watch.Error {
				return fmt.Errorf("Node watch ended")
			}
			if event.Type == watch.Bookmark {
				continue
			}
			n, ok := event.Object.(*corev1.Node)
			if !ok {
				return fmt.Errorf("unexpected Node watch object")
			}
			s.mu.Lock()
			if event.Type == watch.Deleted || !blockpernode.SameStorageState(s.nodes[n.Name], n) {
				s.serial = max(s.serial, s.epoch) + 1
				if s.versions == nil {
					s.versions = map[string]uint64{}
				}
				s.versions[n.Name] = s.serial
			}
			if event.Type == watch.Deleted {
				delete(s.nodes, n.Name)
			} else {
				s.nodes[n.Name] = n.DeepCopy()
			}
			s.mu.Unlock()
		}
	}
}
