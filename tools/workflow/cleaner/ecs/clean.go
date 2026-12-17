/*
 * Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License").
 * You may not use this file except in compliance with the License.
 * A copy of the License is located at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * or in the "license" file accompanying this file. This file is distributed
 * on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
 * express or implied. See the License for the specific language governing
 * permissions and limitations under the License.
 */

package ecs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

const (
	Type          = "ecs"
	clusterPrefix = "aoc-testing"
	taskDefPrefix = "taskdef"
)

var logger = log.New(os.Stdout, fmt.Sprintf("[%s] ", Type), log.LstdFlags)
var errServiceTooNewError = errors.New("service is not past the expiration date")

func Clean(ctx context.Context, cfg aws.Config, expirationDate time.Time) error {
	logger.Printf("Begin to clean ECS Task Definitions")
	client := ecs.NewFromConfig(cfg)

	paginator := ecs.NewListClustersPaginator(client, &ecs.ListClustersInput{})

	var errs []error
	for paginator.HasMorePages() {
		lco, err := paginator.NextPage(ctx)
		if err != nil {
			errs = append(errs, err)
			break
		}

		if len(lco.ClusterArns) == 0 {
			continue
		}

		dco, err := client.DescribeClusters(ctx, &ecs.DescribeClustersInput{Clusters: lco.ClusterArns})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, cluster := range dco.Clusters {
			if !shouldConsiderCluster(cluster) {
				continue
			}
			if err := cleanCluster(ctx, client, expirationDate, cluster); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// cleanCluster deletes a single expired cluster. Clusters that are not yet
// deletable (services not past expiration, or tasks/container instances still
// active or draining) are logged and skipped so the next run retries them.
func cleanCluster(ctx context.Context, client *ecs.Client, expirationDate time.Time, cluster types.Cluster) error {
	if cluster.ActiveServicesCount > 0 {
		err := deleteServices(ctx, client, expirationDate, cluster.ClusterArn)
		if errors.Is(err, errServiceTooNewError) {
			logger.Printf("skipping %s deletion: cluster service not past expiration date", *cluster.ClusterName)
			return nil
		} else if err != nil {
			return fmt.Errorf("unable to remove all services in cluster %s due to %w", *cluster.ClusterName, err)
		}
	}
	logger.Printf("Trying to delete cluster %s", *cluster.ClusterName)
	if _, err := client.DeleteCluster(ctx, &ecs.DeleteClusterInput{Cluster: cluster.ClusterArn}); err != nil {
		if isClusterNotYetDeletable(err) {
			logger.Printf("skipping %s deletion: cluster still has active or draining tasks or container instances", *cluster.ClusterName)
			return nil
		}
		return fmt.Errorf("unable to delete cluster %s due to %w", *cluster.ClusterName, err)
	}
	logger.Printf("Deleted cluster %s successfully", *cluster.ClusterName)
	return nil
}

// isClusterNotYetDeletable reports whether err indicates the cluster still has
// active or draining tasks or container instances.
func isClusterNotYetDeletable(err error) bool {
	var tasksErr *types.ClusterContainsTasksException
	var instancesErr *types.ClusterContainsContainerInstancesException
	return errors.As(err, &tasksErr) || errors.As(err, &instancesErr)
}

func deleteServices(ctx context.Context, client *ecs.Client, expirationDate time.Time, clusterArn *string) error {
	var remainingServices int
	var errs []error
	paginator := ecs.NewListServicesPaginator(client, &ecs.ListServicesInput{Cluster: clusterArn})

	for paginator.HasMorePages() {
		lso, err := paginator.NextPage(ctx)
		if err != nil {
			return err
		}

		if len(lso.ServiceArns) == 0 {
			continue
		}

		dso, err := client.DescribeServices(ctx, &ecs.DescribeServicesInput{Cluster: clusterArn, Services: lso.ServiceArns})
		if err != nil {
			return err
		}
		remainingServices += len(dso.Services)
		for _, service := range dso.Services {
			if !shouldDeleteService(service, expirationDate) {
				return errServiceTooNewError
			}
			logger.Printf("Trying to delete service %s created on %v", *service.ServiceName, *service.CreatedAt)
			if service.TaskDefinition != nil {
				if err = deleteTaskDefinition(ctx, client, expirationDate, service.TaskDefinition); err != nil {
					errs = append(errs, fmt.Errorf("unable to deregister task definition for service %s due to %w", *service.ServiceName, err))
					continue
				}
			}
			if _, err = client.DeleteService(ctx, &ecs.DeleteServiceInput{Cluster: clusterArn, Service: service.ServiceName, Force: aws.Bool(true)}); err != nil {
				errs = append(errs, fmt.Errorf("unable to delete service %s due to %w", *service.ServiceName, err))
				continue
			}
			logger.Printf("Deleted service %s successfully", *service.ServiceName)
			remainingServices--
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if remainingServices > 0 {
		return fmt.Errorf("failed to delete all services")
	}
	return nil
}

func deleteTaskDefinition(ctx context.Context, client *ecs.Client, expirationDate time.Time, taskDefinitionArn *string) error {
	dtdo, err := client.DescribeTaskDefinition(ctx, &ecs.DescribeTaskDefinitionInput{TaskDefinition: taskDefinitionArn})
	if err != nil {
		return err
	}
	taskDefinition := dtdo.TaskDefinition
	if shouldDeregisterTaskDefinition(*taskDefinition, expirationDate) {
		logger.Printf("Trying to de-register task definition %s registered on %v", *taskDefinition.Family, *taskDefinition.RegisteredAt)
		_, err = client.DeregisterTaskDefinition(ctx, &ecs.DeregisterTaskDefinitionInput{TaskDefinition: taskDefinitionArn})
		if err != nil {
			return err
		}
		logger.Printf("De-registered task definition %s successfully", *taskDefinition.Family)
	}
	return nil
}

// shouldConsiderCluster returns true if the cluster name starts with the expected prefix.
func shouldConsiderCluster(cluster types.Cluster) bool {
	return cluster.ClusterName != nil && strings.HasPrefix(*cluster.ClusterName, clusterPrefix)
}

// shouldDeleteService returns true if the service is older than the expiration date.
func shouldDeleteService(service types.Service, expirationDate time.Time) bool {
	return service.CreatedAt != nil && expirationDate.After(*service.CreatedAt)
}

// shouldDeregisterTaskDefinition returns true if the task definition family starts with the expected prefix
// and is older than the expiration date.
func shouldDeregisterTaskDefinition(taskDef types.TaskDefinition, expirationDate time.Time) bool {
	if taskDef.Family == nil || taskDef.RegisteredAt == nil {
		return false
	}
	return strings.HasPrefix(*taskDef.Family, taskDefPrefix) && expirationDate.After(*taskDef.RegisteredAt)
}
