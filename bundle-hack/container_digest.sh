# Do not remove comment lines, they are there to reduce conflicts
# Operator
export OPERATOR_IMAGE_PULLSPEC='registry.redhat.io/edo/external-dns-rhel8-operator@sha256:2a0f064ae30c6c264468737c381caede093de4ff2f2c428b99717e80f25875d2'
# Controller
export OPERAND_IMAGE_PULLSPEC='registry.redhat.io/edo/external-dns-rhel8@sha256:c953abb8ed85dd8c85094a011e125e0e63a048235abf5732c4a56fea52798c4e'
# kube-rbac-proxy
# Latest version of v4.15 tag is used.
# Catalog link (health grade B): https://catalog.redhat.com/en/software/containers/openshift4/ose-kube-rbac-proxy/5cdb2634dd19c778293b4d98?image=6af2e9186f432953c6dbd80b
export KUBE_RBAC_PROXY_IMAGE_PULLSPEC='registry.redhat.io/openshift4/ose-kube-rbac-proxy@sha256:f1c228b649b488d24105a956545c3ed2a331624c9430571c0339089a88d0e5d8'
