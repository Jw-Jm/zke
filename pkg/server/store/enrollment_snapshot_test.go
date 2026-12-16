package store_test

import "yce/pkg/server/store"

func testEnrollmentSnapshot() store.EnrollmentConfigurationSnapshot {
	return store.EnrollmentConfigurationSnapshot{
		EndpointProfileID:       "00000000-0000-0000-0000-000000000010",
		EndpointProfileRevision: 1,
		RegistrationURL:         "http://127.0.0.1:8080",
		QUICAddress:             "127.0.0.1:8443",
		AgentWorkload: store.WorkloadSettings{
			Image: "example.invalid/yce-agent:test", ImagePullPolicy: "IfNotPresent",
			CPURequest: "50m", MemoryLimit: "512Mi",
		},
		AgentNamespace: "yce-system",
	}
}
