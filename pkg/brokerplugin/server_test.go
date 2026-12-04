// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

package brokerplugin

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

type configCapture struct {
	Broker
	config map[string]any
}

func (c *configCapture) Configure(_ context.Context, cfg map[string]any) error {
	c.config = cfg
	return nil
}

func TestConfigurePreservesJSONNumbers(t *testing.T) {
	impl := &configCapture{}
	server := &grpcServer{impl: impl}
	_, err := server.Configure(context.Background(), &brokerpb.ConfigureRequest{
		ConfigJson: []byte(`{"big":9007199254740993,"nested":[{"offset":18446744073709551615}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"big":    json.Number("9007199254740993"),
		"nested": []any{map[string]any{"offset": json.Number("18446744073709551615")}},
	}
	if !reflect.DeepEqual(impl.config, want) {
		t.Fatalf("Configure received %#v, want %#v", impl.config, want)
	}

	_, err = server.Configure(context.Background(), &brokerpb.ConfigureRequest{ConfigJson: []byte(`{} {}`)})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Configure accepted trailing JSON: %v", err)
	}
}

func TestEncodeDeliveryWireRoundTrip(t *testing.T) {
	msg := Message{
		Topic: "topic", Key: "key", Value: []byte{1, 2, 3},
		Headers: map[string]string{"tenant": "t1"}, Partition: 3, Offset: 100,
	}
	wire, err := proto.Marshal(encodeDelivery(5, msg))
	if err != nil {
		t.Fatal(err)
	}
	var got brokerpb.Delivery
	if err := proto.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	want := &brokerpb.Delivery{
		DeliveryId: 5, Topic: msg.Topic, Key: msg.Key, Value: msg.Value,
		Headers: msg.Headers, Partition: msg.Partition, Offset: msg.Offset,
	}
	if !proto.Equal(&got, want) {
		t.Fatalf("decoded %v, want %v", &got, want)
	}
}
