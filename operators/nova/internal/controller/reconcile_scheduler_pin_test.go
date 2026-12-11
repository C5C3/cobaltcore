// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Byte-identity pin for the scheduler Deployment. The goldens below are
// FULL-OBJECT YAML captured from the builder as it stands today, so a changed
// field order or a dropped default surfaces here as a diff instead of as a
// silent pod-template churn that rolls the scheduler on an operator upgrade.
package controller

import (
	"strings"
	"testing"

	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// pinNovaSchedulerDeploymentDefaultGolden is the scheduler Deployment of the
// shared fixture.
const pinNovaSchedulerDeploymentDefaultGolden = `metadata:
  annotations:
    cobaltcore.c5c3.io/sql-connection-cap: 156/162
  labels:
    app.kubernetes.io/component: scheduler
    app.kubernetes.io/instance: nova
    app.kubernetes.io/managed-by: nova-operator
    app.kubernetes.io/name: nova
  name: nova-scheduler
  namespace: openstack
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/component: scheduler
      app.kubernetes.io/instance: nova
      app.kubernetes.io/name: nova
  strategy:
    rollingUpdate:
      maxSurge: 1
      maxUnavailable: 0
    type: RollingUpdate
  template:
    metadata:
      annotations:
        nova.c5c3.io/api-db-connection-hash: apidsn1
        nova.c5c3.io/authtoken-hash: auth3
        nova.c5c3.io/db-connection-hash: celldsn2
        nova.c5c3.io/installed-release: "2026.1"
        nova.c5c3.io/transport-url-hash: bus4
      labels:
        app.kubernetes.io/component: scheduler
        app.kubernetes.io/instance: nova
        app.kubernetes.io/managed-by: nova-operator
        app.kubernetes.io/name: nova
    spec:
      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
          - podAffinityTerm:
              labelSelector:
                matchLabels:
                  app.kubernetes.io/component: scheduler
                  app.kubernetes.io/instance: nova
                  app.kubernetes.io/name: nova
              topologyKey: kubernetes.io/hostname
            weight: 100
      containers:
      - command:
        - nova-scheduler
        - --config-dir
        - /etc/nova/nova.conf.d
        - --config-dir
        - /etc/nova/scheduler.conf.d
        env:
        - name: OS_DEFAULT__TRANSPORT_URL
          valueFrom:
            secretKeyRef:
              key: transport_url
              name: nova-transport-url
        - name: OS_DATABASE__CONNECTION
          valueFrom:
            secretKeyRef:
              key: connection
              name: nova-db-connection
        - name: OS_API_DATABASE__CONNECTION
          valueFrom:
            secretKeyRef:
              key: connection
              name: nova-api-db-connection
        - name: OS_KEYSTONE_AUTHTOKEN__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_SERVICE_USER__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_PLACEMENT__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_NEUTRON__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_CINDER__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: NOVA_AMQP_PORT
          value: "5672"
        image: ghcr.io/c5c3/nova:2026.1
        imagePullPolicy: Always
        lifecycle:
          preStop:
            exec:
              command:
              - /bin/sh
              - -c
              - sleep 5
        name: scheduler
        readinessProbe:
          exec:
            command:
            - /var/lib/openstack/bin/nova-amqp-ready
          failureThreshold: 1
          periodSeconds: 5
          timeoutSeconds: 5
        resources:
          limits:
            memory: 720Mi
          requests:
            cpu: 70m
            memory: 720Mi
        securityContext:
          allowPrivilegeEscalation: false
          capabilities:
            drop:
            - ALL
          readOnlyRootFilesystem: true
          runAsGroup: 42424
          runAsNonRoot: true
          runAsUser: 42424
          seccompProfile:
            type: RuntimeDefault
        volumeMounts:
        - mountPath: /etc/nova/nova.conf.d
          name: config
          readOnly: true
        - mountPath: /etc/nova/scheduler.conf.d
          name: scheduler-overlay
          readOnly: true
        - mountPath: /var/lib/nova
          name: state
        - mountPath: /tmp
          name: tmp
      securityContext:
        fsGroup: 42424
      terminationGracePeriodSeconds: 200
      topologySpreadConstraints:
      - labelSelector:
          matchLabels:
            app.kubernetes.io/component: scheduler
            app.kubernetes.io/instance: nova
            app.kubernetes.io/name: nova
        maxSkew: 1
        topologyKey: topology.kubernetes.io/zone
        whenUnsatisfiable: ScheduleAnyway
      volumes:
      - configMap:
          items:
          - key: logging.ini
            path: logging.ini
          - key: nova.conf
            path: nova.conf
          name: nova-config-abc123
        name: config
      - configMap:
          items:
          - key: scheduler.conf
            path: scheduler.conf
          name: nova-config-abc123
        name: scheduler-overlay
      - emptyDir: {}
        name: state
      - emptyDir: {}
        name: tmp
status: {}
`

// pinNovaSchedulerDeploymentTLSGolden is the same Deployment for a Nova that
// verifies every transport: both schemas' client keypairs and the broker's CA
// bundle.
const pinNovaSchedulerDeploymentTLSGolden = `metadata:
  annotations:
    cobaltcore.c5c3.io/sql-connection-cap: 156/162
  labels:
    app.kubernetes.io/component: scheduler
    app.kubernetes.io/instance: nova
    app.kubernetes.io/managed-by: nova-operator
    app.kubernetes.io/name: nova
  name: nova-scheduler
  namespace: openstack
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/component: scheduler
      app.kubernetes.io/instance: nova
      app.kubernetes.io/name: nova
  strategy:
    rollingUpdate:
      maxSurge: 1
      maxUnavailable: 0
    type: RollingUpdate
  template:
    metadata:
      annotations:
        nova.c5c3.io/api-db-connection-hash: apidsn1
        nova.c5c3.io/authtoken-hash: auth3
        nova.c5c3.io/db-connection-hash: celldsn2
        nova.c5c3.io/installed-release: "2026.1"
        nova.c5c3.io/transport-url-hash: bus4
      labels:
        app.kubernetes.io/component: scheduler
        app.kubernetes.io/instance: nova
        app.kubernetes.io/managed-by: nova-operator
        app.kubernetes.io/name: nova
    spec:
      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
          - podAffinityTerm:
              labelSelector:
                matchLabels:
                  app.kubernetes.io/component: scheduler
                  app.kubernetes.io/instance: nova
                  app.kubernetes.io/name: nova
              topologyKey: kubernetes.io/hostname
            weight: 100
      containers:
      - command:
        - nova-scheduler
        - --config-dir
        - /etc/nova/nova.conf.d
        - --config-dir
        - /etc/nova/scheduler.conf.d
        env:
        - name: OS_DEFAULT__TRANSPORT_URL
          valueFrom:
            secretKeyRef:
              key: transport_url
              name: nova-transport-url
        - name: OS_DATABASE__CONNECTION
          valueFrom:
            secretKeyRef:
              key: connection
              name: nova-db-connection
        - name: OS_API_DATABASE__CONNECTION
          valueFrom:
            secretKeyRef:
              key: connection
              name: nova-api-db-connection
        - name: OS_KEYSTONE_AUTHTOKEN__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_SERVICE_USER__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_PLACEMENT__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_NEUTRON__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: OS_CINDER__PASSWORD
          valueFrom:
            secretKeyRef:
              key: password
              name: nova-service-user
        - name: NOVA_AMQP_PORT
          value: "5672"
        image: ghcr.io/c5c3/nova:2026.1
        imagePullPolicy: Always
        lifecycle:
          preStop:
            exec:
              command:
              - /bin/sh
              - -c
              - sleep 5
        name: scheduler
        readinessProbe:
          exec:
            command:
            - /var/lib/openstack/bin/nova-amqp-ready
          failureThreshold: 1
          periodSeconds: 5
          timeoutSeconds: 5
        resources:
          limits:
            memory: 720Mi
          requests:
            cpu: 70m
            memory: 720Mi
        securityContext:
          allowPrivilegeEscalation: false
          capabilities:
            drop:
            - ALL
          readOnlyRootFilesystem: true
          runAsGroup: 42424
          runAsNonRoot: true
          runAsUser: 42424
          seccompProfile:
            type: RuntimeDefault
        volumeMounts:
        - mountPath: /etc/nova/nova.conf.d
          name: config
          readOnly: true
        - mountPath: /etc/nova/scheduler.conf.d
          name: scheduler-overlay
          readOnly: true
        - mountPath: /var/lib/nova
          name: state
        - mountPath: /tmp
          name: tmp
        - mountPath: /etc/nova-db-tls/api/
          name: api-db-tls
          readOnly: true
        - mountPath: /etc/nova-db-tls/cell/
          name: cell-db-tls
          readOnly: true
        - mountPath: /etc/rabbitmq-ca
          name: rabbitmq-ca
          readOnly: true
      securityContext:
        fsGroup: 42424
      terminationGracePeriodSeconds: 200
      topologySpreadConstraints:
      - labelSelector:
          matchLabels:
            app.kubernetes.io/component: scheduler
            app.kubernetes.io/instance: nova
            app.kubernetes.io/name: nova
        maxSkew: 1
        topologyKey: topology.kubernetes.io/zone
        whenUnsatisfiable: ScheduleAnyway
      volumes:
      - configMap:
          items:
          - key: logging.ini
            path: logging.ini
          - key: nova.conf
            path: nova.conf
          name: nova-config-abc123
        name: config
      - configMap:
          items:
          - key: scheduler.conf
            path: scheduler.conf
          name: nova-config-abc123
        name: scheduler-overlay
      - emptyDir: {}
        name: state
      - emptyDir: {}
        name: tmp
      - name: api-db-tls
        projected:
          defaultMode: 256
          sources:
          - secret:
              items:
              - key: ca.crt
                path: ca.crt
              name: db-ca
          - secret:
              items:
              - key: tls.crt
                path: tls.crt
              - key: tls.key
                path: tls.key
              name: db-client
      - name: cell-db-tls
        projected:
          defaultMode: 256
          sources:
          - secret:
              items:
              - key: ca.crt
                path: ca.crt
              name: db-ca
          - secret:
              items:
              - key: tls.crt
                path: tls.crt
              - key: tls.key
                path: tls.key
              name: db-client
      - name: rabbitmq-ca
        secret:
          defaultMode: 292
          items:
          - key: ca.crt
            path: ca.crt
          secretName: nova-messaging-ca
status: {}
`

// TestPinNovaSchedulerDeployment pins what separates the scheduler from the
// front ends: two config directories, the readiness probe taken off the message
// bus, and no HTTP surface at all. The fixture digests go in because the hash
// annotations are the only thing that rolls a running scheduler once the
// broker, database or service-user credential it started with is rotated. Both
// shapes are rendered at every supported release, and each later render must
// differ from the first in the release strings alone, which is what keeps a
// release-conditional field out of the builder.
func TestPinNovaSchedulerDeployment(t *testing.T) {
	cases := []struct {
		name   string
		nova   func() *novav1alpha1.Nova
		golden string
	}{
		{name: "default", nova: validNova, golden: pinNovaSchedulerDeploymentDefaultGolden},
		{name: "tls", nova: tlsNova, golden: pinNovaSchedulerDeploymentTLSGolden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, release := range []string{"2026.1", "2026.2"} {
				t.Run(release, func(t *testing.T) {
					expectGolden(t, renderYAML(t, buildSchedulerDeployment(atRelease(tc.nova(), release), workloadArtifacts(),
						workloadTestDigests(), testEgressPort)),
						strings.ReplaceAll(tc.golden, "2026.1", release))
				})
			}
		})
	}
}
