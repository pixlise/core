// Licensed to NASA JPL under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. NASA JPL licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

/*
Services used by API endpoint handlers and other bits of code. This is a collection
of common things needed by code, such as:
  - Access to an instance of logger
  - AWS S3 API
  - The current Mongo DB connection
  - Facilities to send user notifications
  - API configuration

among others
*/
package services

import (
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3/s3iface"
	"github.com/aws/aws-sdk-go/service/secretsmanager"
	"github.com/olahol/melody"
	"github.com/pixlise/core/v5/api/config"
	"github.com/pixlise/core/v5/api/sessionuser"
	"github.com/pixlise/core/v5/core/awsutil"
	"github.com/pixlise/core/v5/core/fileaccess"
	"github.com/pixlise/core/v5/core/idgen"
	"github.com/pixlise/core/v5/core/jwtparser"
	"github.com/pixlise/core/v5/core/logger"
	"github.com/pixlise/core/v5/core/mongoDBConnection"
	"github.com/pixlise/core/v5/core/multipartupload"
	"github.com/pixlise/core/v5/core/timestamper"
	protos "github.com/pixlise/core/v5/generated-protos"
	"go.mongodb.org/mongo-driver/mongo"
)

// NOTE: these 2 vars are set during compilation in CI build (see Makefile)
var ApiVersion string
var GitHash string

// This defines some generic interfaces that are used by a lot of the API code. Instead
// of using a bunch of global variables we pass around this services object and other
// code has access to a logger, random string generator etc.
// This comes in very useful when writing unit tests, since we can mock these interfaces

type JobManagerInterface interface {
	SubmitQuantJob(createParams *protos.QuantCreateParams, requestorUserSess *sessionuser.SessionUser, requestorSession *melody.Session) (*protos.JobStatus, error)
	SubmitExpressionJob(scanId, quantId, expressionId, roiId, memoCacheKey string, requestorUserSess *sessionuser.SessionUser, requestorSession *melody.Session) (*protos.JobStatus, error)
	SubmitPythonJob(repoId, branch, scriptName, scanId, quantId, clientRepoId string, requestorUserSess *sessionuser.SessionUser, requestorSession *melody.Session) (*protos.JobStatus, error)

	ListJobs(isAdmin bool, requestorUserId string, skip, limit int64, jobTypes []protos.JobType) ([]*protos.JobStatus, []*protos.JobStatus, uint32, error)

	GetJob(jobId string, isAdmin bool, requestorUserId string) (*protos.JobStatus, *protos.JobGroupConfig, error)

	DeleteScheduledJob(id string) error
	ListScheduledJobs() ([]*protos.ScheduledJob, error)
	GetScheduledJob(string) (*protos.ScheduledJob, error)
	SetScheduledJob(job *protos.ScheduledJob) (*protos.ScheduledJob, error)

	RunScheduledPostImportJobs(scan *protos.ScanItem) ([]string, error)
	RunScheduledJob(job *protos.ScheduledJob, scan *protos.ScanItem) (string, error)

	GarbageCollect() error
}

type APIServices struct {
	// Configuration read in on startup
	Config config.APIConfig

	// Default logger
	Log logger.ILogger

	// Anything talking to S3 should use this
	S3 s3iface.S3API

	// AWS SNS - At time of writing used for triggering Data Import lambda (it gets triggered by SNS
	// from iSDS pipeline, so we also trigger it the same way) and sending email alerts
	SNS awsutil.SNSInterface

	// AWS SQS - At time of writing used for triggering Image Coreg importing lambda
	SQS awsutil.SQSInterface

	EC2 *ec2.EC2

	SecretsManager *secretsmanager.SecretsManager

	// Anything accessing files should use this
	FS fileaccess.FileAccess

	// File storage for scans. only different from FS when storing locally
	ScanFilesFS fileaccess.FileAccess

	// Validation of JWT tokens
	JWTReader jwtparser.IJWTReader

	// ID generator
	IDGen idgen.IDGenerator

	// Timestamp retriever - so can be mocked for unit tests
	TimeStamper timestamper.ITimeStamper

	// Our mongo db connection
	MongoDB *mongo.Database

	// And how we connected to it (so we can run mongodump later if needed)
	MongoConnectInfo mongoDBConnection.MongoConnectionInfo

	Notifier INotifier

	// The unique identifier of this API instance (so we can log/debug issues that are cross-instance!)
	InstanceId string

	JobManager JobManagerInterface

	MultiPartUpload *multipartupload.MultiPartUploadHandler
}
