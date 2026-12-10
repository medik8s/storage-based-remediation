package blockpernode

import (
	"encoding/json"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

// StorageOrderAnnotation is the Node metadata key both publishers update with their storage condition.
const StorageOrderAnnotation = "sbr.medik8s.io/storage-order"

// StorageOrder records accepted reports. Each sequence belongs to its recorded producer.
type StorageOrder struct {
	FailureRevision   string               `json:"failureRevision"`
	FailureProducer   sbdprotocol.Producer `json:"failureProducer"`
	FailureSequence   uint64               `json:"failureSequence"`
	CompletedProducer sbdprotocol.Producer `json:"completedProducer"`
	CompletedSequence uint64               `json:"completedSequence"`
}

func CurrentOrder(node *corev1.Node) (StorageOrder, bool) {
	var order StorageOrder
	if node == nil {
		return order, false
	}
	if raw, present := node.Annotations[StorageOrderAnnotation]; present {
		if strings.TrimSpace(raw) == "null" || json.Unmarshal([]byte(raw), &order) != nil {
			return order, false
		}
	}
	if order.FailureRevision != "" || order.FailureSequence != 0 || order.FailureProducer != (sbdprotocol.Producer{}) {
		if order.FailureRevision == "" || order.FailureSequence == 0 || !order.FailureProducer.Valid() {
			return order, false
		}
	}
	if order.CompletedSequence == 0 {
		if order.CompletedProducer != (sbdprotocol.Producer{}) {
			return order, false
		}
	} else if !order.CompletedProducer.Valid() {
		return order, false
	}
	return order, true
}

func (o StorageOrder) Accepts(status corev1.ConditionStatus, producer sbdprotocol.Producer, sequence uint64) bool {
	if !producer.Valid() || sequence == 0 || (producer == o.CompletedProducer && sequence < o.CompletedSequence) {
		return false
	}
	if status == corev1.ConditionTrue {
		return producer != o.FailureProducer || sequence >= o.FailureSequence
	}
	return status == corev1.ConditionFalse && (producer != o.FailureProducer || sequence > o.FailureSequence)
}

func (o *StorageOrder) record(status corev1.ConditionStatus, producer sbdprotocol.Producer, sequence uint64, revision string) {
	if status == corev1.ConditionTrue {
		if o.NewFailure(producer, sequence) {
			o.FailureProducer = producer
			o.FailureSequence, o.FailureRevision = sequence, revision
		}
	} else {
		o.CompletedProducer, o.CompletedSequence = producer, sequence
	}
}

func (o StorageOrder) NewFailure(producer sbdprotocol.Producer, sequence uint64) bool {
	return o.FailureProducer != producer || sequence > o.FailureSequence
}
