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
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pixlise/core/v4/api/dbCollections"
	"github.com/pixlise/core/v4/core/awsutil"
	"github.com/pixlise/core/v4/core/client"
	"github.com/pixlise/core/v4/core/fileaccess"
	"github.com/pixlise/core/v4/core/logger"
	"github.com/pixlise/core/v4/core/wstestlib"
)

var auth0Params client.Auth0Info

var test1Username, test1Password, test2Username, test2Password string

// This is our complete integration test for the PIXLISE API
//
// It is intended to be run either locally on a dev laptop or in a test environment. It has several pre-requisites:
// - Running MongoDB where API is configured to talk to a database whose content we can wipe on integration test start
// - S3 buckets that API is configured to use, where we can wipe/replace files on integration test start
// - API, freshly started (so no cached things in memory yet)
// - 2 user accounts whose user/password is passed into here as arguments
//
// Integration test can then be started

var apiStorageFileAccess fileaccess.FileAccess
var apiDatasetBucket string
var apiUploadBucket string
var apiUsersBucket string
var apiJobsBucket string

func main() {
	rand.Seed(time.Now().UnixNano())
	//startupTime := time.Now()

	var apiHost string
	var apiDBSecret string
	var expectedAPIVersion string
	var testType string
	var envName string

	flag.StringVar(&apiHost, "apiHost", "", "Host name of API we're testing. Eg: http://localhost:8080 or https://something.pixlise.org")
	flag.StringVar(&apiDBSecret, "apiDBSecret", "", "Mongo secret of the DB the API is connected")
	flag.StringVar(&apiDatasetBucket, "datasetBucket", "", "Dataset bucket the API is using")
	flag.StringVar(&apiUsersBucket, "usersBucket", "", "User Data bucket the API is using")
	flag.StringVar(&apiUploadBucket, "uploadBucket", "", "User uploads bucket the API is using")
	flag.StringVar(&apiJobsBucket, "jobsBucket", "", "Job Data bucket the API is using")
	flag.StringVar(&auth0Params.Domain, "auth0Domain", "", "Auth0 domain for management API")
	flag.StringVar(&auth0Params.ClientId, "auth0ClientId", "", "Auth0 client id for management API")
	//flag.StringVar(&auth0Params.Secret, "auth0Secret", "", "Auth0 secret for management API")
	flag.StringVar(&auth0Params.Audience, "auth0Audience", "", "Auth0 audience")
	flag.StringVar(&expectedAPIVersion, "expectedAPIVersion", "", "Expected API version (version not checked if blank)")
	flag.StringVar(&testType, "testType", "local", "Test type to run: local, env")
	flag.StringVar(&envName, "envName", "unittest", "Environment name (becomes part of DB name to read)")

	flag.StringVar(&test1Username, "test1Username", "", "Username of test account 1")
	flag.StringVar(&test1Password, "test1Password", "", "Password of test account 1")
	flag.StringVar(&test2Username, "test2Username", "", "Username of test account 2")
	flag.StringVar(&test2Password, "test2Password", "", "Password of test account 2")

	flag.Parse()

	if strings.Contains(apiHost, "pixlise.org") && !strings.Contains(apiHost, "review.pixlise.org") && !strings.Contains(apiHost, "dev-api.pixlise.org") {
		fmt.Printf("Can't connect to an env for now: %v\n", apiHost)
		return
	}

	fmt.Printf("Running integration test %v for %v\n", testType, apiHost)

	// Get a session for the bucket region
	sess, err := awsutil.GetSession()
	if err != nil {
		log.Fatalf("Failed to create AWS session. Error: %v", err)
	}

	s3svc, err := awsutil.GetS3(sess)
	if err != nil {
		log.Fatalf("Failed to create AWS S3 service. Error: %v", err)
	}

	apiStorageFileAccess = fileaccess.MakeS3Access(s3svc)
	err = seedBuckets(apiStorageFileAccess, apiDatasetBucket)
	if err != nil {
		panic("Failed to seed buckets")
	}

	if len(expectedAPIVersion) > 0 {
		printTestStart("API Version")
		err := checkAPIVersion(apiHost, expectedAPIVersion)
		printTestResult(err, "")
		if err != nil {
			// If API version call is broken, probably everything is...
			os.Exit(1)
		}
	}

	startTime := time.Now()

	if testType == "env" {
		runEnvTests(apiHost)
	} else if testType == "local" || testType == "ci" {
		// Connect to DB and drop the unit test database
		db := wstestlib.GetDBWithEnvironment(envName)
		fmt.Printf("Integration test DB name: %v\n", db.Name())
		err = db.Drop(context.TODO())
		if err != nil {
			log.Fatal(err)
		}

		dbCollections.InitCollections(db, logger.MakeStdOutErrLogger(false), "")

		runLocalTests(apiHost, testType == "ci")
	} else {
		log.Fatal("Unexpected test type: " + testType)
	}

	fmt.Println("\n==============================")

	if len(failedTestNames) == 0 {
		fmt.Printf("PASSED All Tests in %vsec!\n", time.Since(startTime).Seconds())
		os.Exit(0)
	}

	fmt.Printf("FAILED One or more tests at %vsec:\n", time.Since(startTime).Seconds())
	for _, name := range failedTestNames {
		fmt.Printf("- %v\n", name)
	}
	os.Exit(1)
}

func runEnvTests(apiHost string) {
	// Old env integration test:
	// Login <== we already do this?
	// Verify API version
	// Check alerts pre quant (then again to make sure theyre cleared) <== we won't need to do this
	// Dataset listing, check that more than X come down
	// Download dataset file <== no longer applicable, but we could send a bunch of requests for a given scan
	// Run quants, export+verify, delete
	// Check alerts after quant runs <== we won't need to do this

	testImports(apiHost)
	// TODO: test quant create
	// TODO: download all bits for a given dataset... all proto msgs + context image download(s)
}

func runLocalTests(apiHost string, isCI bool) {
	jwt := testImageGet_PreWS(apiHost) // Must be run before any web sockets log in

	testJobs(apiHost)
	testJobSchedule(apiHost)

	testImage3DPoint(apiHost)

	// Should run anywhere, but easy to do here
	testMemoisation(apiHost, jwt)

	// Test log query (for data import)
	// Run integration test against review env?
	//return

	// *** NOT RUNNING THIS LOCALLY, NO LAMBDA IS STARTED *** testScanImport(apiHost)
	u1Id, u2Id := testNotification(apiHost)
	testImageUpload(apiHost, u1Id, u2Id)
	testImageMultipartUpload(apiHost)
	testImageMatchTransform(apiHost)
	testSelectionMsgs(apiHost)
	testNormalROIBulkWrite(apiHost)
	testQuants(apiHost, !isCI) // We only run the tests that need to start PIQUANT outside of CI for now
	testDiffractionManualPeaks(apiHost)
	testDiffractionStatus(apiHost)
	testPiquantMsgs(apiHost)
	if !isCI {
		testExpressionRuntimeMsgs(apiHost)
	}
	testDataModules(apiHost)
	testUserContent(apiHost, getUserContentTemplate())

	testExpressionModuleRefBulkChange(apiHost)

	testUserSearch(apiHost)
	testUserDetails(apiHost, u1Id, u2Id)
	if !isCI {
		client.ClearJWTCache()
		testUserManagement(apiHost)
	}
	testUserGroups(apiHost)
	testLogMsgs(apiHost)
	testScanData(apiHost, 3) // 3 takes about 5 minutes, 2 is quicker, 1 or less isn't testing enough user->group permission hops
	testDetectorConfig(apiHost)

	testTags(apiHost)
	testROIUserConfiguration(apiHost)
	testScreenConfiguration(apiHost)
	testWidgetData(apiHost)

	// Removed for now, looks like zenodo API changed recently?
	//testDOI(apiHost)
}

func seedBuckets(s3 fileaccess.FileAccess, apiDatasetBucket string) error {
	fs := fileaccess.FSAccess{}
	rootPath := "test-files/seed-scans"
	files, err := fs.ListObjects(".", rootPath)
	if err != nil {
		return err
	}

	for _, file := range files {
		// Lop off the start of the path
		pos := strings.Index(file, rootPath)
		if pos < 0 {
			return fmt.Errorf("Unexpected scan seed data path: %v", file)
		}

		upPath := path.Join("Scans", file[pos+len(rootPath):])
		if exists, _, err := apiStorageFileAccess.ObjectExists(apiDatasetBucket, upPath); err == nil && exists {
			fmt.Printf("s3://%v/%v already exists, skipping upload\n", apiDatasetBucket, upPath)
			continue
		}

		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}

		err = s3.WriteObject(apiDatasetBucket, upPath, data)
		if err != nil {
			return err
		}

		fmt.Printf("Wrote s3://%v/%v...\n", apiDatasetBucket, upPath)
	}

	return nil
}

func getUserContentTemplate() map[string]contentMessaging {
	return map[string]contentMessaging{
		"elementSet": {
			itemName: "elementSet",
			listName: "elementSets",
			invalidItemsToCreate: [][]string{
				{
					`"name": "User1 ElementSet1",
						"lines": []`,
					"Lines must contain at least 1 items",
				},
			},
			validItemsToCreate: [][]string{
				{
					`"name": "User1 ElementSet1",
						"lines": [
							{
								"Z":   14,
								"K":   false,
								"L":   false,
								"M":   true,
								"Esc": false
							},
							{
								"Z":   16,
								"K":   false,
								"L":   true,
								"M":   false,
								"Esc": true
							}
						]`,
					`"name": "User1 ElementSet1",
						"lines": [
							{
								"Z":   14,
								"M":   true
							},
							{
								"Z":   16,
								"L":   true,
								"Esc":   true
							}
						]`,
					`"name": "User1 ElementSet1",
						"atomicNumbers": [
							14, 16
						]`,
				},
			},
			invalidItemsToEdit: [][]string{
				{
					`"name": "This name is way way too long for any element set to seriously be named this way",
						"lines": [
							{
								"Z":   17,
								"K":   false,
								"L":   false,
								"M":   true,
								"Esc": false
							}
						]`,
					"Name is too long",
				},
			},
			validItemsToEdit: [][]string{
				{
					`"name": "User1 ElementSet1-Edited",
						"lines": [
							{
								"Z":   17,
								"K":   false,
								"L":   false,
								"M":   true,
								"Esc": false
							}
						]`,
					`"name": "User1 ElementSet1-Edited",
						"lines": [
							{
								"Z":   17,
								"M":   true
							}
						]`,
					`"name": "User1 ElementSet1-Edited",
						"atomicNumbers": [
							17
						]`,
				},
			},
			objectType:              "OT_ELEMENT_SET",
			u1CreatedItemName:       "User1 ElementSet1",
			u1CreatedItemEditedName: "User1 ElementSet1-Edited",
		},
		"regionOfInterest": {
			itemName: "regionOfInterest",
			listName: "regionsOfInterest",
			invalidItemsToCreate: [][]string{
				{
					`"name": "Invalid ROI",
						"description": "Ye Invalid ROIe",
						"scanId": "048300551"`,
					"ROI must have location or pixel indexes defined",
				},
			},
			validItemsToCreate: [][]string{
				{
					`"name": "User1 ROI1",
						"description": "User1 ROI1",
						"scanId": "048300551",
						"scanEntryIndexesEncoded": [14, 123, -1, 126, 98]`,
					`"name": "User1 ROI1",
						"description": "User1 ROI1",
						"scanId": "048300551",
						"scanEntryIndexesEncoded": [14, 123, -1, 126, 98]`,
					`"name": "User1 ROI1",
						"description": "User1 ROI1",
						"scanId": "048300551"`,
				},
			},
			invalidItemsToEdit: [][]string{
				{
					`"scanId": "048300551",
						"name": "The ROI",
						"imageName": "WhatsAnImageDoingHere.png"`,
					"ROI image and pixel indexes must both be defined",
				},
			},
			validItemsToEdit: [][]string{
				{
					`"scanId": "048300551",
						"name": "The ROI",
						"description": "User1 ROI1",
						"scanEntryIndexesEncoded": [14, 123, -1, 126, 98, 88]`,
					`"scanId": "048300551",
						"name": "The ROI",
						"description": "User1 ROI1",
						"scanEntryIndexesEncoded": [14, 123, -1, 126, 98, 88]`,
					`"scanId": "048300551",
						"description": "User1 ROI1",
						"name": "The ROI"`,
				},
			},
			objectType:              "OT_ROI",
			u1CreatedItemName:       "User1 ROI1",
			u1CreatedItemEditedName: "The ROI",
		},
		"expressionGroup": {
			itemName: "group",
			listName: "groups",
			invalidItemsToCreate: [][]string{
				{
					`"name": "Invalid Expression Group",
						"groupItems": [{"expressionId": "abcd-123", "rangeMin": "12"}]`,
					"GroupItems is too short",
				},
			},
			validItemsToCreate: [][]string{
				{
					`"name": "User1 ExpressionGroup",
						"description": "User1 RGBMix",
						"groupItems": [
							{"expressionId": "red-expr-1", "rangeMin": 0, "rangeMax": 10},
							{"expressionId": "green-expr-1", "rangeMin": 4, "rangeMax": 12},
							{"expressionId": "blue-expr-1"}
						]`,
					`"name": "User1 ExpressionGroup",
						"description": "User1 RGBMix",
						"groupItems": [
							{"expressionId": "red-expr-1", "rangeMax": 10},
							{"expressionId": "green-expr-1", "rangeMin": 4, "rangeMax": 12},
							{"expressionId": "blue-expr-1"}
						]`,
					// List and item are the same
					`"name": "User1 ExpressionGroup",
						"description": "User1 RGBMix",
						"groupItems": [
							{"expressionId": "red-expr-1", "rangeMax": 10},
							{"expressionId": "green-expr-1", "rangeMin": 4, "rangeMax": 12},
							{"expressionId": "blue-expr-1"}
						]`,
				},
			},
			invalidItemsToEdit: [][]string{
				{
					`"name": "User1 ExpressionGroup",
						"description": "User1 RGBMix",
						"groupItems": [
							{"expressionId": "red-expr-2", "rangeMax": 10},
							{"expressionId": "green-expr-1", "rangeMin": 3, "rangeMax": 12},
							{"rangeMax": 133}]`,
					"[2].ExpressionId is too short",
				},
			},
			validItemsToEdit: [][]string{
				{
					`"description": "User1 RGBMix Modified",
						"groupItems": [
							{"expressionId": "red-expr-1", "rangeMax": 19},
							{"expressionId": "green-expr-3", "rangeMin": 4, "rangeMax": 12},
							{"expressionId": "blue-expr-6"}
						]`,
					`"name": "User1 ExpressionGroup",
						"description": "User1 RGBMix Modified",
						"groupItems": [
							{"expressionId": "red-expr-1", "rangeMax": 19},
							{"expressionId": "green-expr-3", "rangeMin": 4, "rangeMax": 12},
							{"expressionId": "blue-expr-6"}
						]`,
					// List and item are the same
					`"name": "User1 ExpressionGroup",
						"description": "User1 RGBMix Modified",
						"groupItems": [
							{"expressionId": "red-expr-1", "rangeMax": 19},
							{"expressionId": "green-expr-3", "rangeMin": 4, "rangeMax": 12},
							{"expressionId": "blue-expr-6"}
						]`,
				},
			},
			objectType:              "OT_EXPRESSION_GROUP",
			u1CreatedItemName:       "User1 ExpressionGroup",
			u1CreatedItemEditedName: "User1 ExpressionGroup",
		},
		"expression": {
			itemName: "expression",
			listName: "expressions",
			invalidItemsToCreate: [][]string{
				{
					`"name": "Invalid Expression",
					"sourceLanguage": "LUA"`,
					"SourceCode is too short",
				},
			},
			validItemsToCreate: [][]string{
				{
					`"name": "User1 Expression",
					"comments": "User1 Expression",
					"sourceLanguage": "LUA",
					"sourceCode": "element(\"Ca\")"`,
					`"name": "User1 Expression",
					"sourceLanguage": "LUA",
					"comments": "User1 Expression",
					"sourceCode": "element(\"Ca\")"`,
					`"name": "User1 Expression",
					"sourceLanguage": "LUA",
					"comments": "User1 Expression"`,
				},
			},
			invalidItemsToEdit: [][]string{
				{
					`"name": "User1 Expression Invalid",
					"comments": "User1 Expression Invalid",
					"sourceLanguage": "PYTHON"`,
					"Invalid source language: PYTHON",
				},
			},
			validItemsToEdit: [][]string{
				{
					`"comments": "User1 Expression Modified",
					"sourceCode": "element(\"Fe\")"`,
					`"name": "User1 Expression",
					"comments": "User1 Expression Modified",
					"sourceLanguage": "LUA",
					"sourceCode": "element(\"Fe\")"`,
					`"name": "User1 Expression",
					"comments": "User1 Expression Modified",
					"sourceLanguage": "LUA"`,
				},
			},
			objectType:              "OT_EXPRESSION",
			u1CreatedItemName:       "User1 Expression",
			u1CreatedItemEditedName: "User1 Expression",
		},
	}
}
