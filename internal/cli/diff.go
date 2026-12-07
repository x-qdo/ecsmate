package cli

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/x-qdo/ecsmate/internal/aws"
	"github.com/x-qdo/ecsmate/internal/config"
	"github.com/x-qdo/ecsmate/internal/diff"
	"github.com/x-qdo/ecsmate/internal/engine"
	"github.com/x-qdo/ecsmate/internal/log"
	"github.com/x-qdo/ecsmate/internal/resources"
)

const (
	ExitCodeSuccess         = 0
	ExitCodeError           = 1
	ExitCodeDiffDetected    = 2
	ExitCodeRolloutFailed   = 3
	ExitCodeImageOnlyChange = 4
)

var diffPruneSchedules bool

var diffCmd = &cobra.Command{
	Use:   "diff",
	Short: "Show diff between desired and current state",
	Long: `Compare the desired state defined in manifests with the current state in ECS.

Outputs a colored unified diff showing what would change if apply is run.

Exit codes:
  0 - No changes detected
  1 - Error occurred
  2 - Changes detected (useful for CI)
  4 - Image-only changes detected (useful for fast-path deployments)`,
	RunE: runDiff,
}

func init() {
	diffCmd.Flags().BoolVar(&diffPruneSchedules, "prune-schedules", false, "Plan deletion of orphan schedules under scheduleCleanupPrefix")
}

func runDiff(cmd *cobra.Command, args []string) error {
	opts := GetGlobalOptions()
	log.Debug("running diff", "manifest", opts.ManifestPath, "values", opts.ValueFiles)

	ctx := context.Background()

	var ssmClient *aws.SSMClient
	if !opts.NoSSM {
		var err error
		ssmClient, err = aws.NewSSMClient(ctx, opts.Region)
		if err != nil {
			log.Warn("failed to initialize SSM client, SSM references will not be resolved", "error", err)
		}
	}

	manifest, err := loadManifest(ctx, &opts, ssmClient)
	if err != nil {
		printManifestError(err, !opts.NoColor)
		os.Exit(ExitCodeError)
	}
	if err := resources.ValidateScheduleCleanup(manifest, diffPruneSchedules); err != nil {
		return err
	}

	var managedSecrets *config.ManagedSecrets
	if manifest.Secrets != nil && manifest.Secrets.Managed != nil {
		managedSecrets, err = config.LoadManagedSecrets(ctx, opts.ManifestPath, manifest.Secrets.Managed, opts.Region)
		if err != nil {
			log.Error("failed to load managed secrets", "error", err)
			os.Exit(ExitCodeError)
		}
		manifest.ResolveManagedSecrets(managedSecrets)

		// Validate that all secret references resolved to valid ARNs
		if secretErrors := manifest.ValidateSecretReferences(); len(secretErrors) > 0 {
			for _, e := range secretErrors {
				log.Error("invalid secret reference", "error", e)
			}
			os.Exit(ExitCodeError)
		}
	}

	clients, err := initAWSClients(ctx, &opts, manifest)
	if err != nil {
		log.Error("failed to initialize AWS clients", "error", err)
		os.Exit(ExitCodeError)
	}

	ingress, err := resources.DiscoverIngress(ctx, clients.ELBV2, manifest)
	if err != nil {
		log.Error("unsafe ingress configuration", "error", err)
		os.Exit(ExitCodeError)
	}

	// Get EventBridge scheduler role ARN if needed
	var schedulerRoleArn string
	if clients.IAM != nil && len(manifest.ScheduledTasks) > 0 {
		schedulerRoleArn, err = clients.IAM.GetOrCreateEventBridgeRole(ctx)
		if err != nil {
			log.Warn("failed to get/create EventBridge role", "error", err)
		}
	}

	builder := resources.NewResourceBuilderWithConfig(resources.ResourceBuilderConfig{
		ECSClient:              clients.ECS,
		SchedulerClient:        clients.Scheduler,
		AutoScalingClient:      clients.AutoScaling,
		ELBV2Client:            clients.ELBV2,
		ServiceDiscoveryClient: clients.ServiceDiscovery,
		CloudWatchClient:       clients.CloudWatch,
		SchedulerGroupName:     manifest.Name,
		PruneSchedules:         diffPruneSchedules,
	})
	state, err := builder.BuildDesiredState(ctx, manifest, schedulerRoleArn, ingress)
	if err != nil {
		log.Error("failed to build desired state", "error", err)
		os.Exit(ExitCodeError)
	}

	planner := engine.NewPlanner()
	plan := planner.GeneratePlan(state)

	renderer := diff.NewRenderer(os.Stdout, opts.NoColor)
	renderer.RenderHeader(manifest.Name)

	if managedSecrets != nil && ssmClient != nil {
		ssmParamsManager := resources.NewSSMParamsManager(ssmClient.Client(), managedSecrets)
		if ssmParamsManager != nil {
			ssmChanges, err := ssmParamsManager.Diff(ctx)
			if err != nil {
				log.Error("failed to diff SSM parameters", "error", err)
				os.Exit(ExitCodeError)
			}
			if len(ssmChanges) > 0 {
				var diffChanges []diff.SSMParamChange
				for _, c := range ssmChanges {
					diffChanges = append(diffChanges, diff.SSMParamChange{
						Name:    c.Name,
						Action:  c.Action,
						OldHash: c.OldHash,
						NewHash: c.NewHash,
					})
				}
				renderer.RenderSSMParamChanges(diffChanges)
			}
		}
	}

	renderer.RenderDiff(plan.Entries)
	renderer.RenderSummary(plan.Summary, manifest.Name)

	if plan.HasChanges() {
		if plan.HasImageOnlyChanges() {
			os.Exit(ExitCodeImageOnlyChange)
		}
		os.Exit(ExitCodeDiffDetected)
	}

	return nil
}

func loadManifest(ctx context.Context, opts *GlobalOptions, ssmResolver *aws.SSMClient) (*config.Manifest, error) {
	loader := config.NewCUELoader()

	evaluated, err := loader.LoadManifest(opts.ManifestPath, opts.ValueFiles, opts.SetValues)
	if err != nil {
		return nil, err
	}

	// Extract manifest field (supports both root-level and nested manifest)
	manifestValue, err := loader.GetManifest(evaluated)
	if err != nil {
		return nil, err
	}

	manifest, err := config.ParseManifest(manifestValue)
	if err != nil {
		return nil, err
	}

	// Resolve SSM references if resolver is provided
	if ssmResolver != nil {
		if err := config.ResolveSSMReferences(ctx, manifest, ssmResolver); err != nil {
			return nil, fmt.Errorf("failed to resolve SSM references: %w", err)
		}
	}

	return manifest, nil
}

type AWSClients struct {
	ECS              *aws.ECSClient
	Scheduler        *aws.SchedulerClient
	AutoScaling      *aws.AutoScalingClient
	IAM              *aws.IAMClient
	ELBV2            *aws.ELBV2Client
	CloudWatch       *aws.CloudWatchLogsClient
	ServiceDiscovery *aws.ServiceDiscoveryClient
}

func initAWSClients(ctx context.Context, opts *GlobalOptions, manifest *config.Manifest) (*AWSClients, error) {
	if err := manifest.ValidateResolvedServiceTags(); err != nil {
		return nil, err
	}
	clients := &AWSClients{}

	cluster := opts.Cluster
	if cluster == "" {
		for _, svc := range manifest.Services {
			if svc.Cluster != "" {
				cluster = svc.Cluster
				break
			}
		}
	}

	var err error
	clients.ECS, err = aws.NewECSClient(ctx, opts.Region, cluster)
	if err != nil {
		return nil, err
	}

	// Cleanup must also inspect schedules when no tasks are rendered.
	if len(manifest.ScheduledTasks) > 0 || manifest.ScheduleCleanupPrefix != "" {
		clients.Scheduler, err = aws.NewSchedulerClient(ctx, opts.Region)
		if err != nil {
			log.Warn("failed to initialize scheduler client", "error", err)
		}
	}
	if len(manifest.ScheduledTasks) > 0 {
		// Initialize IAM client for EventBridge role
		clients.IAM, err = aws.NewIAMClient(ctx, opts.Region)
		if err != nil {
			log.Warn("failed to initialize IAM client", "error", err)
		}
	}

	// Initialize AutoScaling client if any service has auto-scaling config
	for _, svc := range manifest.Services {
		if svc.AutoScaling != nil {
			clients.AutoScaling, err = aws.NewAutoScalingClient(ctx, opts.Region)
			if err != nil {
				log.Warn("failed to initialize auto-scaling client", "error", err)
			}
			break
		}
	}

	// Initialize ELBV2 client if there's an ingress configuration
	if manifest.Ingress != nil {
		clients.ELBV2, err = aws.NewELBV2Client(ctx, opts.Region)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize ELBV2 client: %w", err)
		}
	}

	// Initialize CloudWatch client for log fetching on failures
	clients.CloudWatch, err = aws.NewCloudWatchLogsClient(ctx, opts.Region)
	if err != nil {
		log.Warn("failed to initialize CloudWatch client", "error", err)
	}

	for _, svc := range manifest.Services {
		for _, reg := range svc.ServiceRegistries {
			if reg.ServiceDiscovery == nil {
				continue
			}
			clients.ServiceDiscovery, err = aws.NewServiceDiscoveryClient(ctx, opts.Region)
			if err != nil {
				log.Warn("failed to initialize service discovery client", "error", err)
			}
			return clients, nil
		}
	}

	return clients, nil
}
