package winsecurestore

import "io/fs"

// Read exactly the named journal, committed pointer or referenced digest.
// Recovery never infers authority by enumerating generations or timestamps.
func (s *Store) read(key, name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.directory(key)
	if err != nil {
		return nil, err
	}
	return readFile(dir, name, maxPayload, nil)
}

func (s *Store) readImmutable(key, id string) ([]byte, error) {
	if !validHex(id, 64) {
		return nil, fs.ErrInvalid
	}
	data, err := s.read(key, id)
	if err != nil {
		return nil, err
	}
	if digest(data) != id {
		return nil, ErrUntrusted
	}
	return data, nil
}

func (s *Store) ReadObject(id string) ([]byte, error)   { return s.readImmutable(objects, id) }
func (s *Store) ReadManifest(id string) ([]byte, error) { return s.readImmutable(generations, id) }

// A never-published CURRENT returns an error matching fs.ErrNotExist.
func (s *Store) ReadCurrent() ([]byte, error) { return s.read(serviceRoot, "CURRENT") }
func (s *Store) ReadTransaction(id string) ([]byte, error) {
	if !validID(id) {
		return nil, fs.ErrInvalid
	}
	return s.read(transactions, id)
}
