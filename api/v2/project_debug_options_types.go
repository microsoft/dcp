/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package v2

import (
	"fmt"
	"net/url"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/conversion"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// MaxClientSessionIDLength bounds a client-provided debug session group identifier.
const MaxClientSessionIDLength = 128

// ProjectDebugOptions are the query parameters of a Project debug subresource request.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +k8s:openapi-gen=true
type ProjectDebugOptions struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// ClientSessionID groups this debug stream with others that name the same ID into one logical debug session. The
	// session starts when its first stream connects and ends when none of its streams remains pending or running; streams
	// of that session's child sessions supply the same ID. An ended session admits no new streams.
	// Omitted streams form the default group. It is 1-128 characters of letters, digits, '.', '_' and '-', and requires a
	// tcp-connect-shared adapter, whose streams share one adapter instance.
	ClientSessionID string `json:"clientSessionID,omitempty"`
}

func (opts *ProjectDebugOptions) GetGroupVersionResource() schema.GroupVersionResource {
	return GroupVersion.WithResource("ProjectDebugOptions")
}
func (opts *ProjectDebugOptions) GetObjectMeta() *metav1.ObjectMeta { return &opts.ObjectMeta }
func (opts *ProjectDebugOptions) IsStorageVersion() bool            { return true }
func (opts *ProjectDebugOptions) NamespaceScoped() bool             { return true }
func (opts *ProjectDebugOptions) New() runtime.Object               { return &ProjectDebugOptions{} }
func (opts *ProjectDebugOptions) NewList() runtime.Object           { return &ProjectDebugOptionsList{} }

// Validate reports an invalid client session ID.
func (opts *ProjectDebugOptions) Validate() error {
	if len(opts.ClientSessionID) > MaxClientSessionIDLength {
		return fmt.Errorf("clientSessionID must be at most %d characters", MaxClientSessionIDLength)
	}
	for _, character := range opts.ClientSessionID {
		switch {
		case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9',
			character == '.', character == '_', character == '-':
		default:
			return fmt.Errorf("clientSessionID may contain only letters, digits, '.', '_' and '-'")
		}
	}
	return nil
}

// ProjectDebugOptionsList supports registration; debug options are not persisted.
// +kubebuilder:object:generate=false
type ProjectDebugOptionsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
}

func (list *ProjectDebugOptionsList) DeepCopyObject() runtime.Object {
	copied := &ProjectDebugOptionsList{TypeMeta: list.TypeMeta}
	list.ListMeta.DeepCopyInto(&copied.ListMeta)
	return copied
}
func (list *ProjectDebugOptionsList) GetListMeta() *metav1.ListMeta { return &list.ListMeta }

func init() {
	SchemeBuilder.Register(&ProjectDebugOptions{}, &ProjectDebugOptionsList{})
	SchemeBuilder.SchemeBuilder.Register(RegisterProjectDebugOptionsConversions)
}

// RegisterProjectDebugOptionsConversions lets the API server decode debug subresource query parameters.
func RegisterProjectDebugOptionsConversions(scheme *runtime.Scheme) error {
	return scheme.AddConversionFunc((*url.Values)(nil), (*ProjectDebugOptions)(nil), func(from, to interface{}, _ conversion.Scope) error {
		return urlValuesToProjectDebugOptions(from.(*url.Values), to.(*ProjectDebugOptions))
	})
}

func urlValuesToProjectDebugOptions(in *url.Values, out *ProjectDebugOptions) error {
	if in == nil || out == nil {
		return fmt.Errorf("debug options conversion requires query values and a result object")
	}
	out.ClientSessionID = ""
	values := (*in)["clientSessionID"]
	switch len(values) {
	case 0:
		return nil
	case 1:
		if values[0] == "" {
			return fmt.Errorf("clientSessionID must not be empty when specified")
		}
		out.ClientSessionID = values[0]
		return nil
	default:
		return fmt.Errorf("clientSessionID must be specified at most once")
	}
}
