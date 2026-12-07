package seer

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func getNodeLocation(node *yaml.Node) (line, column int) {
	if node == nil {
		return 0, 0
	}
	return node.Line, node.Column
}

func opDelete(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	if !write {
		return path, nil, errors.New("failed to call Delete() during a read query")
	}

	if value == nil || value.parent == nil {
		return _opDeleteInFileSystem(this, query, write, path, nil)
	} else {
		// else we're dealing with inside
		return _opDeleteInYaml(this, query, write, path, value)
	}
}

func _opDeleteInYaml(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {

	if !write {
		return path, nil, errors.New("failed to call Delete() during a read query")
	}

	if value == nil || value.parent == nil || value.prev == nil {
		return path, nil, errors.New("failed to call Delete() outside a value or document")
	}

	parentNodeContent := value.parent.Content
	value.parent.Content = make([]*yaml.Node, 0)

	for _, elm := range parentNodeContent {
		if elm == value.prev || elm == value.this {
			continue
		}
		value.parent.Content = append(value.parent.Content, elm)
	}

	// Record which document was edited, exactly as opSetInYaml does. Commit
	// marks seer.dirty from this, and Sync only writes dirty documents — so
	// without it the key vanished from the in-memory tree (reads saw it gone)
	// while the file on disk kept it forever.
	query.filePath = value.filePath

	return path, query.result(yamlNode{parent: value.parent, prev: nil, this: nil, filePath: value.filePath}), nil
}

func _opDeleteInFileSystem(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	path = under(path, this.name)

	st, err := query.seer.fs.Stat(path)
	if err != nil {

		// now we know it's a file, it sure is not a yaml file by our standards
		return path, nil, fmt.Errorf("unsupported file `%s`. Is this a Document?", path)

	}

	if st.IsDir() {
		// it's a dir => nothing to be done
		for k := range query.seer.documents {
			if strings.HasPrefix(k, path) {
				delete(query.seer.documents, k)
				delete(query.seer.source, k)
			}
		}
		err := query.seer.fs.RemoveAll(path)
		return path, nil, err
	}
	// let's cleanup
	_, exists := query.seer.documents[path]
	if exists {
		// we know it is a file
		delete(query.seer.documents, path)
		delete(query.seer.source, path)
	}
	err = query.seer.fs.Remove(path)
	return path, nil, err

}

func opSetInYaml(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {

	if !write {
		return path, nil, errors.New("failed to call Set() during a read query")
	}

	if value == nil || value.this == nil {
		return path, nil, errors.New("failed to call Set() outside a document")
	}

	parentNode := value.parent
	curNode := value.this

	curNode_HeadComment := curNode.HeadComment
	curNode_LineComment := curNode.LineComment
	curNode_FootComment := curNode.FootComment

	err := curNode.Encode(this.value)

	curNode.HeadComment = curNode_HeadComment
	curNode.LineComment = curNode_LineComment
	curNode.FootComment = curNode_FootComment

	line, column := getNodeLocation(curNode)
	query.filePath = value.filePath
	query.line = line
	query.column = column
	return path, query.result(yamlNode{parent: parentNode, prev: value.prev, this: curNode, filePath: value.filePath}), err
}

func opGetOrCreate(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	if value == nil {
		if write {
			return _opGetOrCreateInFileSystem(this, query, write, path, nil)
		} else {
			return _opGetInFileSystem(this, query, write, path, nil)
		}
	} else {
		// else we're dealing with inside
		return _opGetInYaml(this, query, write, path, value)
	}
}

func _opGetInYaml(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {

	if value == nil || value.this == nil {
		return path, nil, fmt.Errorf("can not find %s in the empty document %s", this.name, strings.TrimPrefix(path, "/"))
	}

	path = under(path, this.name)
	parentNode := value.parent
	curNode := value.this
	filePath := value.filePath
	if curNode.Kind == yaml.DocumentNode {
		if len(curNode.Content) != 1 {
			return path, nil, fmt.Errorf("failed to process empty document at %s", strings.TrimPrefix(path, "/"))
		}
		parentNode = curNode
		curNode = curNode.Content[0]
	}
	if curNode.Kind == yaml.MappingNode {
		parentNode = curNode
		for i := 0; i+1 < len(curNode.Content); i += 2 {
			if curNode.Content[i].Kind == yaml.ScalarNode && curNode.Content[i].Value == this.name {
				// we got it
				line, column := getNodeLocation(curNode.Content[i+1])
				query.filePath = filePath
				query.line = line
				query.column = column
				return path, query.result(yamlNode{parent: parentNode, prev: curNode.Content[i], this: curNode.Content[i+1], filePath: filePath}), nil
			}
		}

		if write {
			parentNode = curNode
			curNode = &yaml.Node{}
			curNode.Encode(map[string]interface{}{this.name: nil})
			parentNode.Content = append(parentNode.Content, curNode.Content...)
			line, column := getNodeLocation(curNode.Content[1])
			query.filePath = filePath
			query.line = line
			query.column = column
			return path, query.result(yamlNode{parent: parentNode, prev: curNode.Content[0], this: curNode.Content[1], filePath: filePath}), nil
		}
		// else, we return error
		return path, nil, missing(path)

	}
	if curNode.Kind == yaml.SequenceNode {
		_idx, err := strconv.ParseInt(this.name, 0, 32)
		if err != nil {
			return path, nil, fmt.Errorf("failed to process index %s with %w", this.name, err)
		}
		_index := int(_idx)
		if _index >= len(curNode.Content) {
			if write {
				parentNode = curNode
				curNode = &yaml.Node{}
				curNode.Encode(nil)
				parentNode.Content = append(parentNode.Content, curNode)
				line, column := getNodeLocation(curNode)
				query.filePath = filePath
				query.line = line
				query.column = column
				return path, query.result(yamlNode{parent: parentNode, prev: nil, this: curNode, filePath: filePath}), nil
			} else {
				return path, nil, fmt.Errorf("index %d out of range (Length: %d)", _index, len(curNode.Content))
			}
		}

		line, column := getNodeLocation(curNode.Content[_index])
		query.filePath = filePath
		query.line = line
		query.column = column
		return path, query.result(yamlNode{parent: parentNode, prev: nil, this: curNode.Content[_index], filePath: filePath}), nil
	}

	if write {

		curNode.Encode(map[string]interface{}{this.name: nil})
		line, column := getNodeLocation(curNode.Content[1])
		query.filePath = filePath
		query.line = line
		query.column = column
		return path, query.result(yamlNode{parent: parentNode, prev: curNode, this: curNode.Content[1], filePath: filePath}), nil
	}
	//else

	return path, nil, missing(path)
}

func _opGetOrCreateInFileSystem(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	path = under(path, this.name)
	filePath := path + ".yaml"
	if doc, exists := query.seer.documents[filePath]; exists {
		line, column := getNodeLocation(doc)
		query.filePath = filePath
		query.line = line
		query.column = column
		return filePath, query.result(yamlNode{parent: nil, this: doc, filePath: filePath}), nil
	}
	if at, doc, found, err := openDocument(query, path, filePath); found || err != nil {
		return at, doc, err
	}
	st, err := query.seer.fs.Stat(path)
	if err != nil {
		if err = query.seer.fs.Mkdir(path, 0750); err != nil {
			return path, nil, fmt.Errorf("creating directory %s failed with %w", path, err)
		}
		return path, nil, nil
	}
	if st.IsDir() {
		return path, nil, nil
	}
	return path, nil, fmt.Errorf("unsupported file `%s`", path)
}

func _opGetInFileSystem(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	path = under(path, this.name)
	filePath := path + ".yaml"
	if doc, exists := query.seer.documents[filePath]; exists {
		line, column := getNodeLocation(doc)
		query.filePath = filePath
		query.line = line
		query.column = column
		return filePath, query.result(yamlNode{parent: nil, this: doc, filePath: filePath}), nil
	}
	if at, doc, found, err := openDocument(query, path, filePath); found || err != nil {
		return at, doc, err
	}
	st, err := query.seer.fs.Stat(path)
	if err != nil {
		return path, nil, fmt.Errorf("fetching %s failed with %w", path, err)
	}
	if st.IsDir() {
		return path, nil, nil
	}
	return path, nil, fmt.Errorf("unsupported file `%s`", path)
}

// openDocument loads the document filePath names, when there is one: a document wins
// over a folder of its name, which is what the document keeps beside it.
func openDocument(query *Query, path, filePath string) (string, *yamlNode, bool, error) {
	st, err := query.seer.fs.Stat(filePath)
	if err != nil {
		return path, nil, false, nil
	}
	if st.IsDir() {
		return path, nil, false, fmt.Errorf("not allowed directory `%s.yaml`", path)
	}
	doc, err := query.seer.loadYamlDocument(filePath)
	if err != nil {
		return path, nil, true, err
	}
	line, column := getNodeLocation(doc)
	query.filePath = filePath
	query.line = line
	query.column = column
	return filePath, query.result(yamlNode{parent: nil, this: doc, filePath: filePath}), true, nil
}

func opCreateDocument(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	path += "/" + this.name + ".yaml"
	// Check for it first

	doc, exists := query.seer.documents[path]
	if exists {
		line, column := getNodeLocation(doc)
		query.filePath = path
		query.line = line
		query.column = column
		return path, query.result(yamlNode{parent: nil, this: doc, filePath: path}), nil
	}

	st, err := query.seer.fs.Stat(path)
	if err == nil {
		if st.IsDir() {
			return path, nil, fmt.Errorf("can't create document: `%s` is a directory", path)
		}
	} else { // we need to create
		if write {
			if err := query.seer.fs.WriteFile(path, nil, 0o640); err != nil {
				return path, nil, fmt.Errorf("creating yaml file %s failed with %w", path, err)
			}
		} else {
			return path, nil, fmt.Errorf("Document: `%s` does not exist", path)
		}

	}

	doc, err = query.seer.loadYamlDocument(path)
	if err != nil {
		return path, nil, err
	}
	line, column := getNodeLocation(doc)
	query.filePath = path
	query.line = line
	query.column = column
	return path, query.result(yamlNode{parent: nil, this: doc, filePath: path}), nil
}

// opWriteDocument writes a document's text whole, or removes the document and its
// folder when it carries none. The seer forgets what it held of the document, so the
// next read parses the file as written.
func opWriteDocument(this op, query *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	if !write {
		return path, nil, errors.New("failed to write a document during a read query")
	}
	if value != nil && value.this != nil {
		return path, nil, fmt.Errorf("can't write the document %s inside a document", this.name)
	}
	folder := under(path, this.name)
	file := folder + ".yaml"
	delete(query.seer.documents, file)
	delete(query.seer.source, file)
	delete(query.seer.dirty, file)
	text, ok := this.value.(string)
	if !ok {
		if err := query.seer.fs.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return file, nil, err
		}
		for k := range query.seer.documents {
			if strings.HasPrefix(k, folder+"/") {
				delete(query.seer.documents, k)
				delete(query.seer.source, k)
				delete(query.seer.dirty, k)
			}
		}
		return file, nil, query.seer.fs.RemoveAll(folder)
	}
	if err := query.seer.fs.MkdirAll(rooted(path), 0o750); err != nil {
		return file, nil, err
	}
	return file, nil, query.seer.fs.WriteFile(file, []byte(text), 0o640)
}
