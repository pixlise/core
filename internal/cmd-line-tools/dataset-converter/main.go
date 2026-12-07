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

package main

import (
	"flag"
	"fmt"
	"io/ioutil"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/cloudwatchlogs"
	"github.com/pixlise/core/v4/api/dataimport"
	"github.com/pixlise/core/v4/core/awsutil"
	"github.com/pixlise/core/v4/core/fileaccess"
	"github.com/pixlise/core/v4/core/logger"
	"github.com/pixlise/core/v4/core/mongoDBConnection"
	protos "github.com/pixlise/core/v4/generated-protos"
	"go.mongodb.org/mongo-driver/mongo"
)

func main() {
	fmt.Println("==============================")
	fmt.Println("=  PIXLISE dataset importer  =")
	fmt.Println("==============================")

	ilog := logger.MakeStdOutErrLogger(false)

	// This can be run in various modes...

	var argImportFrom = flag.String("source", "local", "Source to import from: local, cloud, trigger")
	var argDatasetBucket = flag.String("dataset-bucket", "", "Dataset bucket name")
	var argPseudoPath = flag.String("pseudo-path", "", "Path to pseudo-intensity file")
	var argImportPath = flag.String("import-path", "", "Path to import directory")
	var argConfigBucket = flag.String("config-bucket", "", "Config bucket name")
	var argManualUploadBucket = flag.String("manual-bucket", "", "Manual uploads bucket name")
	var argDatasetID = flag.String("dataset-id", "", "Dataset ID to import")
	var argTrigger = flag.String("trigger", "", "SNS trigger message, serialised as string")
	var argMongoSecret = flag.String("mongo-secret", "", "Secret string to allow connection to Mongo")
	var argEnvName = flag.String("env-name", "", "Environment name, to determine database name to use (prefixed with pixlise-)")
	var argCloudwatchLogName = flag.String("lambda-cloudwatch-log", "", "Name of lambda cloudwatch log to read for harvesting trigger messages")

	flag.Parse()

	if len(*argEnvName) <= 0 {
		log.Fatalln("No database name specified")
	}

	var datasetIDImported string
	var err error

	sess, err := awsutil.GetSession()
	if err != nil {
		log.Fatalf("AWS GetSession failed: %v", err)
	}

	svc, err := awsutil.GetS3(sess)
	if err != nil {
		log.Fatalf("AWS GetS3 failed: %v", err)
	}

	localFS := &fileaccess.FSAccess{}
	remoteFS := fileaccess.MakeS3Access(svc)

	// Connect to mongo
	mongoClient, _, err := mongoDBConnection.ConnectToMongo(sess, *argMongoSecret, ilog, false)
	if err != nil {
		log.Fatalf("Failed to connect to mongo DB: %v", err)
	}

	db := mongoClient.Database(mongoDBConnection.GetDatabaseName("pixlise", *argEnvName))

	// Ensure this exists
	if len(*argDatasetBucket) <= 0 {
		log.Fatalf("dataset-bucket not set")
	}

	switch *argImportFrom {
	case "local":
		// Ensure these exist
		if len(*argImportPath) <= 0 {
			log.Fatalf("import-path not set")
		}
		if len(*argPseudoPath) <= 0 {
			log.Fatalf("pseudo-path not set")
		}
		if len(*argDatasetID) <= 0 {
			log.Fatalf("dataset-id not set")
		}

		workingDir := ""
		workingDir, err = ioutil.TempDir("", "data-converter")
		if err != nil {
			log.Fatalf("Failed to create working dir: %v", err)
		}
		datasetIDImported, err = dataimport.ImportFromLocalFileSystem(localFS, remoteFS, db, workingDir, *argImportPath, *argPseudoPath, *argDatasetBucket, *argDatasetID, ilog)
	case "cloud":
		// Ensure these exist
		if len(*argConfigBucket) <= 0 {
			log.Fatalf("config-bucket not set")
		}
		if len(*argManualUploadBucket) <= 0 {
			log.Fatalf("manual-bucket not set")
		}
		if len(*argDatasetID) <= 0 {
			log.Fatalf("dataset-id not set")
		}

		var summary *protos.ScanItem
		_, summary, _, _, err = dataimport.ImportDataset(localFS, remoteFS, *argConfigBucket, *argManualUploadBucket, *argDatasetBucket, db, *argDatasetID, ilog, true)
		datasetIDImported = summary.Id
	case "lambda-reprocess":
		// Need the same args as lambda gets
		if len(*argConfigBucket) <= 0 {
			log.Fatalf("config-bucket not set")
		}
		if len(*argManualUploadBucket) <= 0 {
			log.Fatalf("manual-bucket not set")
		}
		if len(*argCloudwatchLogName) <= 0 {
			log.Fatalf("lambda-cloudwatch-log not set")
		}
		if len(*argDatasetID) <= 0 {
			log.Fatalf("dataset-id not set")
		}

		// argDatasetBucket already checked above
		// argEnvName already checked above
		// argMongoSecret already checked above

		// We also need a cloudwatch log location to harvest trigger records from
		triggerMsgs, err := harvestTriggerMsgsFromCloudwatch(sess, *argConfigBucket, *argDatasetBucket, *argManualUploadBucket, *argCloudwatchLogName, *argDatasetID, db)
		if err == nil {
			if len(triggerMsgs) <= 0 {
				err = fmt.Errorf("Cloudwatch contained no trigger messages")
			} else {
				// Import each one
				fmt.Printf(">>> Importing %v trigger messages...\n", len(triggerMsgs))

				for c, t := range triggerMsgs {
					fmt.Println("-----------------------------------")
					fmt.Printf(">>> Importing trigger message %v...\n", c+1)
					var result dataimport.ImportResult
					result, err = dataimport.ImportForTrigger([]byte(t), *argConfigBucket, *argDatasetBucket, *argManualUploadBucket, db, ilog, remoteFS)
					if result.Logger != nil {
						result.Logger.Close()
					}
					fmt.Printf("Importer reported changes: \"%v\", isUpdate: %v\n", result.WhatChanged, result.IsUpdate)
				}
			}
		}

	case "trigger":
		/* An example case, where trigger message is set to:
		{
			"datasetaddons": {
				"dir": "dataset-addons/089063943/custom-meta.json",
				"log": "dataimport-12345678"
			}
		}*/
		// Ensure these exist
		if len(*argConfigBucket) <= 0 {
			log.Fatalf("config-bucket not set")
		}
		if len(*argManualUploadBucket) <= 0 {
			log.Fatalf("manual-bucket not set")
		}
		if len(*argTrigger) <= 0 {
			log.Fatalf("trigger not set")
		}

		var result dataimport.ImportResult
		result, err = dataimport.ImportForTrigger([]byte(*argTrigger), *argConfigBucket, *argDatasetBucket, *argManualUploadBucket, db, ilog, remoteFS)
		if result.Logger != nil {
			result.Logger.Close()
		}
		fmt.Printf("Importer reported changes: \"%v\", isUpdate: %v\n", result.WhatChanged, result.IsUpdate)

	default:
		log.Fatalf("Unknown source: %v", *argImportFrom)
		return
	}

	if err != nil {
		ilog.Errorf("Import error: %v", err)
		os.Exit(1)
	}

	ilog.Infof("Import complete. ID was: \"%v\"", datasetIDImported)
}

func harvestTriggerMsgsFromCloudwatch(sess *session.Session,
	argConfigBucket, argDatasetBucket, argManualUploadBucket,
	argCloudwatchLogName, argDatasetID string,
	db *mongo.Database) ([]string, error) {
	// Loop through cloudwatch logs and find ImportForTrigger entries that contain argDatasetID in the zip path, then run a trigger-based
	// import for each of those

	cw := cloudwatchlogs.New(sess)

	fmt.Printf("Querying log streams for group: %v...\n", argCloudwatchLogName)

	streams, err := cw.DescribeLogStreams(&cloudwatchlogs.DescribeLogStreamsInput{LogGroupName: aws.String(argCloudwatchLogName)})
	if err != nil {
		return nil, err
	}

	triggerPrefix := `ImportForTrigger: `
	type MsgAndTime struct {
		msg string
		ts  time.Time
	}
	triggerMsgs := []MsgAndTime{}

	for _, ls := range streams.LogStreams {
		fmt.Printf("Reading log stream: %v...\n", *ls.LogStreamName)

		// Query each log stream
		evts, err := cw.GetLogEvents(&cloudwatchlogs.GetLogEventsInput{
			//Limit:         &limit,
			LogGroupName:  aws.String(argCloudwatchLogName),
			LogStreamName: aws.String(*ls.LogStreamName),
		})

		if err != nil {
			return nil, err
		}

		for _, evt := range evts.Events {
			if !strings.HasPrefix(*evt.Message, triggerPrefix) {
				continue
			}

			trigger := (*evt.Message)[len(triggerPrefix)+1:]
			trigger = strings.Trim(trigger, "\"\n ")

			// Try read it
			sourceBucket, sourceFilePath, datasetID, jobId, ts, err := dataimport.DecodeImportTrigger([]byte(trigger))

			if err != nil {
				log.Fatalf("Failed to read trigger message:\n%v\n\nError was: %v", trigger, err)
			}

			if len(sourceBucket) <= 0 || len(sourceFilePath) <= 0 || len(datasetID) <= 0 || len(jobId) <= 0 {
				log.Fatalf("Trigger message not in expected format, failed to read source bucket/path, datasetId or jobId:\n%v", trigger)
			}

			// If it's one of ours...
			if datasetID != argDatasetID {
				fmt.Printf("Ignoring trigger for dataset ID: %v\n", datasetID)
				continue
			}

			if ts.IsZero() {
				log.Fatalf("Message had no time stamp: %v\n", trigger)
			}

			triggerMsgs = append(triggerMsgs, MsgAndTime{trigger, ts})
		}
	}

	// Sort them by event time
	slices.SortFunc(triggerMsgs, func(a, b MsgAndTime) int {
		return a.ts.Compare(b.ts)
	})

	result := []string{}
	for _, t := range triggerMsgs {
		result = append(result, t.msg)
	}

	return result, nil
}
