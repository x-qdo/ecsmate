package resources

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"

	"github.com/x-qdo/ecsmate/internal/config"
)

const tagsTestTaskDef = "arn:aws:ecs:us-east-1:123456789:task-definition/web:1"

func taggedService(desired *config.Service, current *types.Service) *ServiceResource {
	desired.Name, desired.Cluster, desired.DesiredCount = "web", "test", 2
	if current != nil {
		current.ServiceName = aws.String("web")
		current.TaskDefinition = aws.String(tagsTestTaskDef)
		current.DesiredCount = 2
	}
	return &ServiceResource{Name: "web", Desired: desired, Current: current, TaskDefinitionArn: tagsTestTaskDef}
}

func TestServiceTags_CreateInput(t *testing.T) {
	r := taggedService(&config.Service{
		Tags:                 map[string]string{"Tenant": "thf", "Environment": "stage"},
		PropagateTags:        "SERVICE",
		EnableECSManagedTags: aws.Bool(true),
	}, nil)

	input, err := r.ToCreateInput()
	if err != nil {
		t.Fatal(err)
	}
	if input.PropagateTags != types.PropagateTagsService {
		t.Errorf("propagateTags = %q, want SERVICE", input.PropagateTags)
	}
	if !input.EnableECSManagedTags {
		t.Error("enableECSManagedTags not set")
	}
	got := make(map[string]string)
	for _, tag := range input.Tags {
		got[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if len(input.Tags) != 2 || got["Tenant"] != "thf" || got["Environment"] != "stage" {
		t.Errorf("unexpected service tags: %v", got)
	}
}

func TestServiceTags_UnsetLeavesRequestsAlone(t *testing.T) {
	r := taggedService(&config.Service{}, &types.Service{})

	create, err := r.ToCreateInput()
	if err != nil {
		t.Fatal(err)
	}
	if create.Tags != nil || create.PropagateTags != "" || create.EnableECSManagedTags {
		t.Errorf("create input changed without tag settings: %+v", create)
	}
	update, err := r.ToUpdateInput()
	if err != nil {
		t.Fatal(err)
	}
	if update.PropagateTags != "" || update.EnableECSManagedTags != nil || update.ForceNewDeployment {
		t.Errorf("update input changed without tag settings: %+v", update)
	}
	r.determineAction()
	if r.Action != ServiceActionNoop {
		t.Errorf("action = %s, want NOOP", r.Action)
	}
}

func TestServiceTags_PropagationChangeUpdatesAndReplacesTasks(t *testing.T) {
	r := taggedService(&config.Service{PropagateTags: "SERVICE"}, &types.Service{})

	r.determineAction()
	if r.Action != ServiceActionUpdate {
		t.Fatalf("action = %s, want UPDATE", r.Action)
	}
	input, err := r.ToUpdateInput()
	if err != nil {
		t.Fatal(err)
	}
	if input.PropagateTags != types.PropagateTagsService {
		t.Errorf("propagateTags = %q, want SERVICE", input.PropagateTags)
	}
	if !input.ForceNewDeployment {
		t.Error("running tasks keep their old tags unless replaced; want ForceNewDeployment")
	}
}

func TestServiceTags_NoneMatchesUnsetCurrent(t *testing.T) {
	r := taggedService(&config.Service{PropagateTags: "NONE"}, &types.Service{})

	r.determineAction()
	if r.Action != ServiceActionNoop {
		t.Errorf("action = %s, want NOOP (AWS reports no propagation as empty)", r.Action)
	}
}

func TestServiceTags_ManagedTagsChange(t *testing.T) {
	for _, test := range []struct {
		name string
		want bool
	}{{"enable", true}, {"disable", false}} {
		t.Run(test.name, func(t *testing.T) {
			r := taggedService(&config.Service{EnableECSManagedTags: aws.Bool(test.want)},
				&types.Service{EnableECSManagedTags: !test.want})
			r.determineAction()
			if r.Action != ServiceActionUpdate {
				t.Fatalf("action = %s, want UPDATE", r.Action)
			}
			input, err := r.ToUpdateInput()
			if err != nil {
				t.Fatal(err)
			}
			if input.EnableECSManagedTags == nil || *input.EnableECSManagedTags != test.want || !input.ForceNewDeployment {
				t.Errorf("want enableECSManagedTags=%t with a new deployment, got %v / %v", test.want, input.EnableECSManagedTags, input.ForceNewDeployment)
			}
		})
	}
}

func TestServiceTags_MissingTags(t *testing.T) {
	r := taggedService(&config.Service{Tags: map[string]string{"Tenant": "thf", "Environment": "stage"}},
		&types.Service{Tags: []types.Tag{
			{Key: aws.String("Tenant"), Value: aws.String("thf")},
			{Key: aws.String("Environment"), Value: aws.String("sandbox")},
			{Key: aws.String("Owner"), Value: aws.String("someone else")},
		}})

	missing := r.missingTags()
	if len(missing) != 1 || missing["Environment"] != "stage" {
		t.Errorf("missing = %v, want only Environment=stage", missing)
	}
	r.determineAction()
	if r.Action != ServiceActionTag {
		t.Errorf("action = %s, want TAG", r.Action)
	}
}

func TestServiceTags_AllPresentIsNoop(t *testing.T) {
	r := taggedService(&config.Service{Tags: map[string]string{"Tenant": "thf"}, PropagateTags: "SERVICE"},
		&types.Service{
			PropagateTags: types.PropagateTagsService,
			Tags:          []types.Tag{{Key: aws.String("Tenant"), Value: aws.String("thf")}, {Key: aws.String("Owner"), Value: aws.String("x")}},
		})

	r.determineAction()
	if r.Action != ServiceActionNoop {
		t.Errorf("action = %s, want NOOP", r.Action)
	}
}
