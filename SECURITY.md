# noPerfection's security.

## ZAP extension
Service managers are using ZAP (Zeromq Authentication Protocol) but extend it.
Whenever a socket A tries to connect to manager M, then manager M will reload the topology and look for the
public key to see is it available there or not.
If so, that key will be added automatically but in order to do that, that manager itself must be in the allowed list of the manager M's configuration:

The handshake will try to add itself to the allowed list of the service. Its done in `manager/handshake.go` file's `allowCaller` method of `NodeHandshake`.

> **this is dangerous, it means any service who has access to the topology config could add itself. so test it in the future to secure the topology config and no one can access it**

> **even the fact that topology config is public json file is dangerous todo to secure it out**
> **even the fact that topology are merged and remotely others can embed files is dangerous todo secure it out**
> **how about topology configurations that are located across machines? How about if its across computer but isolated? How allowCaller can set itself to another config file or config file on another machine?**