# svmotion

Terminal UI that migrates several VMs at a time between two clusters in one vCenter.

    ./svmotion -url vcenter.example.com -user me@vsphere.local

Pick a source cluster, a destination cluster, the VMs, and whether storage stays
in place or moves to another datastore. Nothing changes until you press `y` on
the review screen.

- The password is prompted for, or read from `GOVC_PASSWORD`. `GOVC_URL`,
  `GOVC_USERNAME` and `GOVC_INSECURE` work too.
- Self-signed vCenter certificate: use `-ca ca.pem`, or `-insecure` to skip verification.
- `-parallel N` sets how many run at once (default 4; `+`/`-` on the review screen).
- On the VM screen, `s` cycles the sort between name, disk used and disk size (provisioned),
  largest first, and `p` hides or shows powered-off VMs. Selected VMs stay selected when hidden.
- Pools are matched by path under the cluster, then by unique name. VMs without
  a match, in a vApp, or lacking network or storage access in the destination are skipped.
- DRS places the VM if the destination has it on; otherwise the usable host with
  most free memory is chosen.
- If DRS placement fails with `StorageVmotionIncompatible` but vCenter's own check of
  the move is clean, the VM is retried once on an explicitly chosen host.
- When a move fails, the log has the full vCenter fault plus the errors and warnings
  from vCenter's own relocate check of the same move.
- Results are appended to `svmotion.log`. The exit code is 1 if any VM did not migrate.

Build for Linux:

    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o svmotion-linux-amd64 .

Test (uses a simulated vCenter):

    go test ./...
