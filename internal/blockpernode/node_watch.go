package blockpernode

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// OwnNodeStore keeps the latest own-Node object received from the watch. The
// writer reads it instead of issuing a health GET on every publication cycle.
type OwnNodeStore struct {
	mu   sync.RWMutex
	node *corev1.Node
}

// Current returns a copy of the last observed Node, or nil before the first
// add event.
func (s *OwnNodeStore) Current() *corev1.Node {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.node == nil {
		return nil
	}
	return s.node.DeepCopy()
}

func (s *OwnNodeStore) set(node *corev1.Node) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.node = node
}

// WatchOwnNode starts a filtered watch for the agent's own Node. It returns
// after the initial list has been synced; the watch then runs until ctx ends.
// onChange is called for every add, delete and relevant update, including a
// reconnection that delivers a change missed while the watch was down.
func WatchOwnNode(
	ctx context.Context,
	c client.Client,
	nodeName string,
	store *OwnNodeStore,
	onChange func(),
) error {
	withWatch, ok := c.(client.WithWatch)
	if !ok {
		return fmt.Errorf("client does not support watch")
	}
	if store == nil {
		return fmt.Errorf("own Node store is nil")
	}
	selector := fields.OneTermEqualSelector("metadata.name", nodeName)
	listWatch := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			opts.FieldSelector = selector.String()
			list := &corev1.NodeList{}
			options := &client.ListOptions{FieldSelector: selector, Raw: &opts}
			if err := withWatch.List(ctx, list, options); err != nil {
				return nil, err
			}
			return list, nil
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = selector.String()
			return withWatch.Watch(ctx, &corev1.NodeList{}, &client.ListOptions{FieldSelector: selector, Raw: &opts})
		},
	}
	informer := cache.NewSharedIndexInformer(listWatch, &corev1.Node{}, 0, cache.Indexers{})
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if node, ok := obj.(*corev1.Node); ok {
				store.set(node)
				onChange()
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldNode, oldOK := oldObj.(*corev1.Node)
			newNode, newOK := newObj.(*corev1.Node)
			if !newOK {
				return
			}
			store.set(newNode)
			if !oldOK || nodeObservationChanged(oldNode, newNode) {
				onChange()
			}
		},
		DeleteFunc: func(obj interface{}) {
			store.set(nil)
			onChange()
		},
	}); err != nil {
		return fmt.Errorf("register own Node watch handler: %w", err)
	}
	go informer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return fmt.Errorf("own Node watch did not sync")
	}
	return nil
}

// nodeObservationChanged reports whether a Node update can affect the storage
// condition, its ordering record or the agent observation. Kubelet status
// churn that leaves those fields alone does not trigger a publication.
func nodeObservationChanged(oldNode, newNode *corev1.Node) bool {
	if oldNode == nil || newNode == nil || oldNode.UID != newNode.UID {
		return true
	}
	if !reflect.DeepEqual(Condition(oldNode), Condition(newNode)) {
		return true
	}
	if oldNode.Annotations[StorageOrderAnnotation] != newNode.Annotations[StorageOrderAnnotation] {
		return true
	}
	if oldNode.Annotations[AgentObservationAnnotation] != newNode.Annotations[AgentObservationAnnotation] {
		return true
	}
	return false
}
