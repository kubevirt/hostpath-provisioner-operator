package helper

//HppOperatorDeployment is a string yaml of the hpp operator deployment
var HppOperatorDeployment string = 
`apiVersion: apps/v1
kind: Deployment
metadata:
  labels:
    prometheus.hostpathprovisioner.kubevirt.io: "true"
  name: hostpath-provisioner-operator
spec:
  replicas: 1
  selector:
    matchLabels:
      name: hostpath-provisioner-operator
  strategy: {}
  template:
    metadata:
      annotations:
        openshift.io/required-scc: restricted-v2
      labels:
        name: hostpath-provisioner-operator
        np.kubevirt.io/allow-access-cluster-services: "true"
        prometheus.hostpathprovisioner.kubevirt.io: "true"
    spec:
      containers:
      - command:
        - hostpath-provisioner-operator
        env:
        - name: WATCH_NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
        - name: POD_NAME
          valueFrom:
            fieldRef:
              fieldPath: metadata.name
        - name: INSTALLER_PART_OF_LABEL
          valueFrom:
            fieldRef:
              fieldPath: metadata.labels['app.kubernetes.io/part-of']
        - name: INSTALLER_VERSION_LABEL
          valueFrom:
            fieldRef:
              fieldPath: metadata.labels['app.kubernetes.io/version']
        - name: OPERATOR_NAME
          value: hostpath-provisioner-operator
        - name: OPERATOR_IMAGE
          value: quay.io/kubevirt/hostpath-provisioner-operator:latest
        - name: PROVISIONER_IMAGE
          value: quay.io/kubevirt/hostpath-provisioner:latest
        - name: CSI_PROVISIONER_IMAGE
          value: quay.io/kubevirt/hostpath-csi-driver:latest
        - name: NODE_DRIVER_REG_IMAGE
          value: registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.2.0
        - name: LIVENESS_PROBE_IMAGE
          value: registry.k8s.io/sig-storage/livenessprobe:v2.3.0
        - name: CSI_SNAPSHOT_IMAGE
          value: registry.k8s.io/sig-storage/csi-snapshotter:v8.2.0
        - name: CSI_SIG_STORAGE_PROVISIONER_IMAGE
          value: registry.k8s.io/sig-storage/csi-provisioner:v3.4.1
        - name: VERBOSITY
          value: "3"
        - name: MONITORING_NAMESPACE
        image: quay.io/kubevirt/hostpath-provisioner-operator:latest
        imagePullPolicy: Always
        livenessProbe:
          failureThreshold: 1
          httpGet:
            path: /livez
            port: 6060
            scheme: HTTP
          initialDelaySeconds: 30
          periodSeconds: 5
        name: hostpath-provisioner-operator
        ports:
        - containerPort: 8443
          name: metrics
          protocol: TCP
        readinessProbe:
          failureThreshold: 1
          httpGet:
            path: /readyz
            port: 6060
            scheme: HTTP
          initialDelaySeconds: 5
          periodSeconds: 5
        resources:
          requests:
            cpu: 10m
            memory: 150Mi
        securityContext:
          allowPrivilegeEscalation: false
          capabilities:
            drop:
            - ALL
          readOnlyRootFilesystem: true
          runAsNonRoot: true
          seccompProfile:
            type: RuntimeDefault
        volumeMounts:
        - mountPath: /tmp/k8s-webhook-server/serving-certs
          name: apiservice-cert
      serviceAccountName: hostpath-provisioner-operator
      volumes:
      - name: apiservice-cert
        secret:
          defaultMode: 420
          items:
          - key: tls.crt
            path: tls.crt
          - key: tls.key
            path: tls.key
          secretName: hostpath-provisioner-operator-webhook-service-cert
status: {}
`
