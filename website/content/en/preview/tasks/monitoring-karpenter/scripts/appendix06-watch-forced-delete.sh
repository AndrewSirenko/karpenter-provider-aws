# The forced deletion shows up as a Disrupted event on the pod.
kubectl get events --field-selector reason=Disrupted -o custom-columns=TIME:.lastTimestamp,POD:.involvedObject.name,MESSAGE:.message
