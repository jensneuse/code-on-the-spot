package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

//go:embed vm/startup.sh
var startupScript string

const (
	dataDiskSuffix = "-data"
	firewallName   = "spot-allow-iap-ssh"
	natRouter      = "spot-nat"
	networkTag     = "spot-ssh"
	// IAP TCP forwarding connects from this range.
	iapRange = "35.235.240.0/20"
	// Set by the budget guard function when the monthly budget is spent.
	budgetFlag = "spot-budget-exceeded"
)

func newCompute(ctx context.Context, cfg Config, dir string) (*compute.Service, error) {
	// Without the pings, requests after a network change keep going to the
	// dead connection for up to 46 seconds.
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.HTTP2 = &http.HTTP2Config{SendPingTimeout: 3 * time.Second, PingTimeout: 3 * time.Second}
	return compute.NewService(ctx, option.WithHTTPClient(&http.Client{
		Transport: &oauth2.Transport{Source: newTokenSource(ctx, cfg.Project, dir), Base: base},
	}))
}

func isNotFound(err error) bool {
	gerr, ok := errors.AsType[*googleapi.Error](err)
	return ok && gerr.Code == http.StatusNotFound
}

func (a *App) instance(ctx context.Context) (*compute.Instance, error) {
	inst, err := a.gce.Instances.Get(a.cfg.Project, a.cfg.Zone, a.cfg.Name).Context(ctx).Do()
	if isNotFound(err) {
		return nil, nil
	}
	return inst, err
}

func (a *App) waitZoneOp(ctx context.Context, op *compute.Operation) error {
	for op.Status != "DONE" {
		var err error
		op, err = a.gce.ZoneOperations.Wait(a.cfg.Project, a.cfg.Zone, op.Name).Context(ctx).Do()
		if err != nil {
			return err
		}
	}
	return opError(op)
}

// checkNAT checks the Cloud NAT that gives the VM outbound internet access,
// so it needs no public IP and nothing can reach it from the internet. The
// NAT is set up once by an administrator (README, Google Cloud setup).
func (a *App) checkNAT(ctx context.Context, subnet string) error {
	region := a.cfg.Zone[:strings.LastIndex(a.cfg.Zone, "-")]
	router, err := a.gce.Routers.Get(a.cfg.Project, region, natRouter).Context(ctx).Do()
	if isNotFound(err) {
		return fmt.Errorf("cloud NAT router %s is missing in %s; create it as described in the README", natRouter, region)
	}
	if err != nil {
		return err
	}
	if !strings.HasSuffix(router.Network, "/networks/default") {
		return fmt.Errorf("router %s is on network %s, not the default network", natRouter, router.Network)
	}
	for _, nat := range router.Nats {
		// A private NAT gives no internet access.
		if nat.Type == "PRIVATE" {
			continue
		}
		switch nat.SourceSubnetworkIpRangesToNat {
		case "ALL_SUBNETWORKS_ALL_IP_RANGES", "ALL_SUBNETWORKS_ALL_PRIMARY_IP_RANGES":
			return nil
		case "LIST_OF_SUBNETWORKS":
			for _, sn := range nat.Subnetworks {
				// The VM's address is the subnet's primary range.
				if strings.HasSuffix(sn.Name, "/"+subnet) &&
					(slices.Contains(sn.SourceIpRangesToNat, "ALL_IP_RANGES") || slices.Contains(sn.SourceIpRangesToNat, "PRIMARY_IP_RANGE")) {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("the NAT of router %s does not cover %s; the VM would have no internet access", natRouter, subnet)
}

// defaultSubnet is the default network's subnet in the configured zone's
// region, as the tail of its URL.
func (a *App) defaultSubnet() string {
	return "regions/" + a.cfg.Zone[:strings.LastIndex(a.cfg.Zone, "-")] + "/subnetworks/default"
}

// dropPublicIP removes the public IP of a VM created with one.
// It also checks the NAT on every connect: without it a private VM has no
// internet access.
func (a *App) dropPublicIP(ctx context.Context, inst *compute.Instance) error {
	for _, nic := range inst.NetworkInterfaces {
		if !strings.HasSuffix(nic.Network, "/networks/default") {
			return fmt.Errorf("the VM is on network %s; spot's NAT and firewall cover only the default network", nic.Network)
		}
		if len(nic.Ipv6AccessConfigs) > 0 {
			return fmt.Errorf("the VM has an external IPv6 address on %s; remove it, spot keeps the VM unreachable from the internet", nic.Name)
		}
		i := strings.Index(nic.Subnetwork, "regions/")
		if i < 0 {
			return fmt.Errorf("the VM's interface %s has no subnet (a legacy network); spot needs the default VPC network", nic.Name)
		}
		if err := a.checkNAT(ctx, nic.Subnetwork[i:]); err != nil {
			return err
		}
		for _, ac := range nic.AccessConfigs {
			op, err := a.gce.Instances.DeleteAccessConfig(a.cfg.Project, a.cfg.Zone, inst.Name, ac.Name, nic.Name).Context(ctx).Do()
			if err != nil {
				return err
			}
			if err := a.waitZoneOp(ctx, op); err != nil {
				return err
			}
		}
	}
	return nil
}

func opError(op *compute.Operation) error {
	if op.Error == nil {
		return nil
	}
	var msgs []string
	for _, e := range op.Error.Errors {
		msgs = append(msgs, e.Code+": "+e.Message)
	}
	return errors.New(strings.Join(msgs, "; "))
}

// budgetExceeded reports the project metadata flag the budget guard sets.
func (a *App) budgetExceeded(ctx context.Context) (string, error) {
	p, err := a.gce.Projects.Get(a.cfg.Project).Context(ctx).Do()
	if err != nil {
		return "", err
	}
	if p.CommonInstanceMetadata != nil {
		for _, it := range p.CommonInstanceMetadata.Items {
			if it.Key == budgetFlag && it.Value != nil {
				return *it.Value, nil
			}
		}
	}
	return "", nil
}

// checkFirewall checks that SSH is allowed only through IAP: spot's rule
// exists and the default network's open rules are gone. An administrator
// sets this up once (README, Google Cloud setup).
func (a *App) checkFirewall(ctx context.Context) error {
	fw, err := a.gce.Firewalls.Get(a.cfg.Project, firewallName).Context(ctx).Do()
	if isNotFound(err) {
		return fmt.Errorf("firewall rule %s is missing; create it as described in the README", firewallName)
	} else if err != nil {
		return err
	}
	// A rule of that name that allows more is not spot's.
	ok := fw.Direction == "INGRESS" && !fw.Disabled && strings.HasSuffix(fw.Network, "/networks/default") &&
		slices.Equal(fw.SourceRanges, []string{iapRange}) && slices.Equal(fw.TargetTags, []string{networkTag}) &&
		len(fw.SourceTags) == 0 && len(fw.Allowed) == 1 && fw.Allowed[0].IPProtocol == "tcp" &&
		slices.Equal(fw.Allowed[0].Ports, []string{"22"})
	if !ok {
		return fmt.Errorf("firewall rule %s allows more than SSH from IAP to %s; recreate it as described in the README", firewallName, networkTag)
	}
	for _, name := range []string{"default-allow-ssh", "default-allow-rdp", "default-allow-icmp", "default-allow-internal"} {
		_, err := a.gce.Firewalls.Get(a.cfg.Project, name).Context(ctx).Do()
		if err == nil {
			return fmt.Errorf("firewall rule %s is still there; delete it as described in the README", name)
		}
		if !isNotFound(err) {
			return err
		}
	}
	return nil
}

func (a *App) createInstance(ctx context.Context) error {
	if err := a.checkNAT(ctx, a.defaultSubnet()); err != nil {
		return err
	}
	if err := a.checkFirewall(ctx); err != nil {
		return err
	}
	zone := "zones/" + a.cfg.Zone
	diskType := zone + "/diskTypes/" + a.cfg.DiskType
	dataName := a.cfg.Name + dataDiskSuffix
	data := &compute.AttachedDisk{DeviceName: "data", AutoDelete: false}
	if disk, err := a.gce.Disks.Get(a.cfg.Project, a.cfg.Zone, dataName).Context(ctx).Do(); err == nil {
		// Only spot's own disk is attached and mounted as /data.
		if disk.Labels["spot"] != "data" {
			return fmt.Errorf("disk %s exists without the label spot=data; if it is spot's data disk, label it with your own login: "+
				"gcloud compute disks add-labels %s --labels=spot=data --zone=%s --project=%s", dataName, dataName, a.cfg.Zone, a.cfg.Project)
		}
		data.Source = zone + "/disks/" + dataName
	} else if isNotFound(err) {
		data.InitializeParams = &compute.AttachedDiskInitializeParams{DiskName: dataName, DiskSizeGb: a.cfg.DataGB, DiskType: diskType,
			Labels: map[string]string{"spot": "data"}}
	} else {
		return err
	}
	meta, err := a.managedMetadata()
	if err != nil {
		return err
	}
	var items []*compute.MetadataItems
	for _, k := range slices.Sorted(maps.Keys(meta)) {
		items = append(items, &compute.MetadataItems{Key: k, Value: new(meta[k])})
	}
	op, err := a.gce.Instances.Insert(a.cfg.Project, a.cfg.Zone, &compute.Instance{
		Name:        a.cfg.Name,
		MachineType: zone + "/machineTypes/" + a.cfg.Machine,
		Labels:      map[string]string{"spot": "vm"},
		Tags:        &compute.Tags{Items: []string{networkTag}},
		Scheduling: &compute.Scheduling{
			ProvisioningModel:         "SPOT",
			InstanceTerminationAction: "STOP",
			AutomaticRestart:          new(false),
			OnHostMaintenance:         "TERMINATE",
		},
		Disks: []*compute.AttachedDisk{
			{
				Boot: true, AutoDelete: true,
				InitializeParams: &compute.AttachedDiskInitializeParams{
					SourceImage: "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64",
					DiskSizeGb:  a.cfg.BootGB,
					DiskType:    diskType,
				},
			},
			data,
		},
		NetworkInterfaces: []*compute.NetworkInterface{{
			Network: "global/networks/default",
			NicType: "GVNIC",
			// No public IP: outbound traffic goes through Cloud NAT, inbound only through IAP.
		}},
		Metadata: &compute.Metadata{Items: items},
	}).Context(ctx).Do()
	if err != nil {
		return err
	}
	return a.waitZoneOp(ctx, op)
}

// startInstance retries while the zone has no spot capacity.
func (a *App) startInstance(ctx context.Context, suspended bool) error {
	deadline := time.Now().Add(20 * time.Minute)
	for {
		var op *compute.Operation
		var err error
		if suspended {
			op, err = a.gce.Instances.Resume(a.cfg.Project, a.cfg.Zone, a.cfg.Name).Context(ctx).Do()
		} else {
			op, err = a.gce.Instances.Start(a.cfg.Project, a.cfg.Zone, a.cfg.Name).Context(ctx).Do()
		}
		if err == nil {
			err = a.waitZoneOp(ctx, op)
		}
		if err == nil || !isCapacityError(err) || time.Now().After(deadline) {
			return err
		}
		a.say("no spot capacity in %s right now, retrying in 30s (%v)", a.cfg.Zone, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(30 * time.Second):
		}
	}
}

func isCapacityError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "RESOURCE_POOL_EXHAUSTED") || strings.Contains(s, "does not have enough resources") ||
		strings.Contains(s, "STOCKOUT")
}
